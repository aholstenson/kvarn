package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// Bounds on the diff GetSessionDiff and WatchSessionDiff return.
const (
	defaultSessionDiffBytes = 1 << 20
	maxSessionDiffBytes     = 16 << 20
)

// Bounds on each side of the file GetSessionFile returns.
const (
	defaultSessionFileBytes = 1 << 20
	maxSessionFileBytes     = 16 << 20
)

// liveReadTimeout bounds one read of a session's live workspace. A read that
// meets a VM in the middle of a suspend waits at the sandbox's suspend gate,
// and the checkpoint is the better answer then.
var liveReadTimeout = 20 * time.Second

// sessionWork is where a session's work is when a read starts: the commits in
// the host clone, and the live workspace when the session has a VM.
type sessionWork struct {
	clonePath string
	// base is the commit the session started from.
	base       string
	checkpoint string
	// baseBranch is the branch the chat merges from.
	baseBranch string
	// live reads the VM's workspace. Nil when the read uses the checkpoint;
	// liveMissing then says why.
	live        sandbox.LiveWorkspace
	liveMissing string
}

// sessionWork finds where the session's work is. wantLive asks for the live
// workspace too. The run's lock is held only to copy the fields: the guest
// commands of a read run without it, so a read never holds up the run's loop.
func (s *Service) sessionWork(ctx context.Context, sess *session.Session, wantLive bool) (sessionWork, error) {
	var w sessionWork
	if run := s.interactiveRunFor(sess.ID); run != nil {
		run.mu.Lock()
		if run.started {
			w.clonePath, w.base, w.checkpoint = run.clonePath, run.baseCommit, run.checkpoint
		}
		w.baseBranch = run.spec.baseBranch
		run.mu.Unlock()
	}
	sb, missing := s.liveSandbox(sess)
	w.liveMissing = missing
	if sb != nil && wantLive {
		if lw, ok := sb.(sandbox.LiveWorkspace); !ok {
			w.liveMissing = "the session's sandbox cannot read its live workspace"
		} else {
			w.live, w.liveMissing = lw, ""
		}
	}
	if w.clonePath == "" {
		info, err := s.sessionMgr.GetSuspendInfo(ctx, sess.ID)
		if errors.Is(err, session.ErrSuspendInfoNotFound) {
			return sessionWork{}, connect.Errorf(connect.CodeFailedPrecondition,
				"session %s has no work on this host yet", sess.ID)
		}
		if err != nil {
			return sessionWork{}, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		w.clonePath, w.base, w.checkpoint = info.ClonePath, info.BaseCommit, info.CheckpointCommit
		w.live = nil
	}
	if w.baseBranch == "" {
		w.baseBranch = sess.BaseBranch
	}
	if w.base == "" {
		return sessionWork{}, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has no work on this host yet", sess.ID)
	}
	if w.checkpoint == "" {
		w.checkpoint = w.base
	}
	return w, nil
}

// liveSandbox returns the sandbox of the session's VM when a guest command can
// run in it now, or nil and why not. The run's lock is held only to copy the
// sandbox, never across a guest command.
func (s *Service) liveSandbox(sess *session.Session) (Sandbox, string) {
	run := s.interactiveRunFor(sess.ID)
	if run == nil {
		if sess.State == session.StateSuspended {
			return nil, "the session is suspended"
		}
		return nil, "the session has no VM on this host"
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	switch {
	case !run.started:
		return nil, "the session has not started yet"
	case run.suspended:
		return nil, "the session is suspended"
	case run.sandbox == nil:
		return nil, "the session has no VM"
	case sess.State == session.StateSuspending:
		// The suspend holds new guest commands until the VM is back, so a
		// command now would only wait.
		return nil, "the session is suspending"
	}
	return run.sandbox, ""
}

// wantsLive reports whether a request asks for the live workspace.
func wantsLive(source v1.SessionContentSource) bool {
	return source == v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE
}

// clampLimit turns a requested byte limit into the one a read uses.
func clampLimit(requested int64, def, most int) int {
	if requested <= 0 {
		return def
	}
	return int(min(requested, int64(most)))
}

// cutDiff cuts diff to at most limit bytes, at the start of a rune.
func cutDiff(diff string, limit int) (string, bool) {
	if len(diff) <= limit {
		return diff, false
	}
	cut := limit
	for cut > 0 && !utf8RuneStart(diff[cut]) {
		cut--
	}
	return diff[:cut], true
}

// A chat's diff is the "files changed" view of a pull request: it starts at
// the merge base of the work and the base branch, not at the commit the
// session started from. When the agent merges new commits of the base branch
// into its work, the diff then shows only the work's own changes, and not
// everything that the merge brought in.
//
// The base branch is the one that the chat's git endpoint serves as origin:
// the namespace ref in the host clone. The checkpoint diff finds the merge
// base in the host clone. The live diff finds it in the guest, with the
// commit of that namespace ref when the guest has it, so that both sources
// measure from the same commit, and else with the guest's own
// refs/remotes/origin/<base>. A merge base that cannot be found, for
// example because the clone is shallow, gives the commit the session started
// from, as does a session without the ref.
//
// upstreamTip returns the commit of the base branch that the chat's git
// endpoint serves, or "" when the clone has no such ref.
func upstreamTip(ctx context.Context, w sessionWork) string {
	if w.baseBranch == "" {
		return ""
	}
	tip, err := gitscm.ResolveRef(ctx, w.clonePath, chatGitRefPrefix+w.baseBranch)
	if err != nil {
		return ""
	}
	return tip
}

// checkpointDiffBase returns the commit that the checkpoint diff starts at.
// See upstreamTip.
func checkpointDiffBase(ctx context.Context, w sessionWork, tip string) string {
	if tip == "" {
		return w.base
	}
	mb, err := mergeBase(ctx, w.clonePath, w.checkpoint, tip)
	if err != nil {
		slog.Debug("could not find the merge base of a chat's work and its base branch", "error", err)
	}
	if mb == "" {
		return w.base
	}
	return mb
}

// mergeBase returns the merge base of two commits in repoDir, or "" when
// they have none that the repository holds.
func mergeBase(ctx context.Context, repoDir, a, b string) (string, error) {
	out, err := gitscm.Run(ctx, gitscm.Cmd{Dir: repoDir, Sub: "merge-base", Operands: []string{a, b}})
	if err != nil {
		// merge-base exits 1 when the commits have no common ancestor.
		var ee interface{ ExitCode() int }
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// sessionDiff reads the session's diff from the source asked for. A live read
// that fails falls back to the checkpoint and says why. The response's
// BaseCommit is the commit the diff starts at.
func (s *Service) sessionDiff(ctx context.Context, sess *session.Session, source v1.SessionContentSource, limit int) (*v1.GetSessionDiffResponse, error) {
	w, err := s.sessionWork(ctx, sess, wantsLive(source))
	if err != nil {
		return nil, err
	}
	tip := upstreamTip(ctx, w)
	resp := &v1.GetSessionDiffResponse{CheckpointCommit: w.checkpoint}
	if wantsLive(source) {
		if w.live != nil {
			err := s.liveDiff(ctx, w, tip, limit, resp)
			if err == nil {
				return resp, nil
			}
			w.liveMissing = "the live workspace could not be read: " + err.Error()
		}
		resp.FallbackReason = w.liveMissing
	}

	from := checkpointDiffBase(ctx, w, tip)
	resp.BaseCommit = from
	// One byte more than the limit shows where the cut falls in a rune.
	diff, truncated, paths, err := gitscm.DiffCommitsLimited(ctx, w.clonePath, from, w.checkpoint, limit+1)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("diff the session's work: %w", err).Error())
	}
	tree, err := gitscm.TreeOf(ctx, w.clonePath, w.checkpoint)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read the checkpoint's tree: %w", err).Error())
	}
	diff, cut := cutDiff(diff, limit)
	resp.Source = v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT
	resp.Revision = tree
	resp.Diff = diff
	resp.Truncated = truncated || cut
	resp.ChangedPaths = paths
	return resp, nil
}

// liveDiff fills resp from the session's live workspace. tip is the commit of
// the base branch in the host clone, or "".
func (s *Service) liveDiff(ctx context.Context, w sessionWork, tip string, limit int, resp *v1.GetSessionDiffResponse) error {
	ctx, cancel := context.WithTimeout(ctx, liveReadTimeout)
	defer cancel()
	tree, err := w.live.SnapshotWorkspace(ctx)
	if err != nil {
		return err
	}
	from := w.base
	if w.baseBranch != "" {
		var upstreams []string
		if tip != "" {
			upstreams = append(upstreams, tip)
		}
		upstreams = append(upstreams, "refs/remotes/origin/"+w.baseBranch)
		mb, err := w.live.WorkspaceMergeBase(ctx, upstreams)
		if err != nil {
			return err
		}
		if mb != "" {
			from = mb
		}
	}
	d, err := w.live.DiffWorkspace(ctx, from, tree, limit+1)
	if err != nil {
		return err
	}
	diff, cut := cutDiff(d.Diff, limit)
	resp.BaseCommit = from
	resp.Source = v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE
	resp.Revision = tree
	resp.Diff = diff
	resp.Truncated = d.Truncated || cut
	resp.ChangedPaths = d.Paths
	return nil
}

// GetSessionDiff returns the session's changes from the merge base of its
// work and its base branch (see upstreamTip), by default to its newest
// checkpoint commit in the host clone, which needs no VM. A request for the live workspace reads the VM, and falls back to the
// checkpoint when the session has no VM or the VM does not answer.
func (s *Service) GetSessionDiff(ctx context.Context, req *v1.GetSessionDiffRequest) (*v1.GetSessionDiffResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceGetSessionDiffProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	limit := clampLimit(req.MaxBytes, defaultSessionDiffBytes, maxSessionDiffBytes)
	return s.sessionDiff(ctx, sess, req.Source, limit)
}

// GetSessionFile returns one file of the session's work, from the checkpoint
// or the live workspace like GetSessionDiff, and optionally the same file in
// the base commit.
func (s *Service) GetSessionFile(ctx context.Context, req *v1.GetSessionFileRequest) (*v1.GetSessionFileResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceGetSessionFileProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if err := sandbox.ValidateRepoPath(req.Path); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	limit := clampLimit(req.MaxBytes, defaultSessionFileBytes, maxSessionFileBytes)
	w, err := s.sessionWork(ctx, sess, wantsLive(req.Source))
	if err != nil {
		return nil, err
	}
	resp := &v1.GetSessionFileResponse{Path: req.Path, BaseCommit: w.base, CheckpointCommit: w.checkpoint}

	done := false
	if wantsLive(req.Source) {
		if w.live != nil {
			err := s.liveFile(ctx, w, req.Path, limit, resp)
			if err == nil {
				done = true
			} else {
				w.liveMissing = "the live workspace could not be read: " + err.Error()
			}
		}
		if !done {
			resp.FallbackReason = w.liveMissing
		}
	}
	if !done {
		tree, err := gitscm.TreeOf(ctx, w.clonePath, w.checkpoint)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read the checkpoint's tree: %w", err).Error())
		}
		f, err := gitscm.ReadTreeFile(ctx, w.clonePath, w.checkpoint, req.Path, limit)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read %s: %w", req.Path, err).Error())
		}
		resp.Source = v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT
		resp.Revision = tree
		resp.File = sessionFileToProto(f.Exists, f.Mode, f.Size, f.Content, f.Truncated)
	}

	if req.IncludeBase {
		f, err := gitscm.ReadTreeFile(ctx, w.clonePath, w.base, req.Path, limit)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("read %s in the base commit: %w", req.Path, err).Error())
		}
		resp.Base = sessionFileToProto(f.Exists, f.Mode, f.Size, f.Content, f.Truncated)
	}
	return resp, nil
}

// liveFile fills resp with the file at path in the session's live workspace.
func (s *Service) liveFile(ctx context.Context, w sessionWork, path string, limit int, resp *v1.GetSessionFileResponse) error {
	ctx, cancel := context.WithTimeout(ctx, liveReadTimeout)
	defer cancel()
	tree, err := w.live.SnapshotWorkspace(ctx)
	if err != nil {
		return err
	}
	f, err := w.live.ReadWorkspaceFile(ctx, tree, path, limit)
	if err != nil {
		return err
	}
	resp.Source = v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE
	resp.Revision = tree
	resp.File = sessionFileToProto(f.Exists, f.Mode, f.Size, f.Content, f.Truncated)
	return nil
}

// sessionFileToProto converts a file read from a git tree into its wire form.
func sessionFileToProto(exists bool, mode string, size int64, content []byte, truncated bool) *v1.SessionFile {
	if !exists {
		return &v1.SessionFile{}
	}
	return &v1.SessionFile{
		Exists:    true,
		Mode:      fileModeToProto(mode),
		Content:   content,
		Size:      size,
		Truncated: truncated,
	}
}

func fileModeToProto(mode string) v1.FileMode {
	switch mode {
	case "100644":
		return v1.FileMode_FILE_MODE_REGULAR
	case "100755":
		return v1.FileMode_FILE_MODE_EXECUTABLE
	case "120000":
		return v1.FileMode_FILE_MODE_SYMLINK
	case "160000":
		return v1.FileMode_FILE_MODE_SUBMODULE
	default:
		return v1.FileMode_FILE_MODE_UNSPECIFIED
	}
}

// How WatchSessionDiff combines a burst of changes. A diff is computed once
// no change has come for diffDebounce, but never later than diffMaxDelay
// after the first change of the burst, so an agent that never pauses is
// still followed.
var (
	diffDebounce = 300 * time.Millisecond
	diffMaxDelay = 2 * time.Second
)

// diffWatchers holds one diffTracker per session that has watchers.
type diffWatchers struct {
	mu       sync.Mutex
	trackers map[string]*diffTracker
}

// diffTracker computes a session's live diff for all of its watchers, so N
// watchers cost one diff per change and not N. It follows the session's
// events, computes a new diff after a change, and gives each watcher the
// newest diff. A watcher that reads slowly only misses the diffs in between;
// it never holds up the tracker or the agent.
type diffTracker struct {
	s      *Service
	id     string
	log    *slog.Logger
	cancel context.CancelFunc
	// now asks for a diff without the debounce, for a new watcher.
	now chan struct{}

	mu   sync.Mutex
	subs map[*diffSubscriber]struct{}
	// limit is the largest limit a watcher asked for. The diff is computed
	// to it and cut for each watcher.
	limit int
	// latest is the newest diff and latestLimit the limit it was computed
	// to. Nil until the first diff.
	latest      *v1.GetSessionDiffResponse
	latestLimit int
}

// diffSubscriber is one WatchSessionDiff stream. Its fields other than limit
// and notify are guarded by the tracker's mu.
type diffSubscriber struct {
	limit  int
	notify chan struct{}
	// pending is the newest diff the stream has not taken yet.
	pending *v1.GetSessionDiffResponse
	// ended is set when the session reached a terminal state.
	ended bool
}

// wakeUp wakes a goroutine that waits on ch, without ever blocking.
func wakeUp(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// subscribeDiff adds a watcher to the session's tracker, and starts the
// tracker when it is the first. The watcher gets the newest diff at once when
// there is one, or the tracker computes one now.
func (s *Service) subscribeDiff(sessionID string, limit int) (*diffTracker, *diffSubscriber) {
	w := &s.diffWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.trackers == nil {
		w.trackers = map[string]*diffTracker{}
	}
	t := w.trackers[sessionID]
	if t == nil {
		ctx, cancel := context.WithCancel(context.Background())
		t = &diffTracker{
			s:      s,
			id:     sessionID,
			log:    slog.Default().With("session_id", sessionID),
			cancel: cancel,
			now:    make(chan struct{}, 1),
			subs:   map[*diffSubscriber]struct{}{},
		}
		w.trackers[sessionID] = t
		go t.run(ctx)
	}
	sub := &diffSubscriber{limit: limit, notify: make(chan struct{}, 1)}
	t.mu.Lock()
	t.subs[sub] = struct{}{}
	t.limit = max(t.limit, limit)
	if t.latest != nil && t.latestLimit >= limit {
		sub.pending = t.latest
		wakeUp(sub.notify)
	} else {
		wakeUp(t.now)
	}
	t.mu.Unlock()
	return t, sub
}

// unsubscribeDiff removes a watcher. The tracker stops with its last one.
func (s *Service) unsubscribeDiff(t *diffTracker, sub *diffSubscriber) {
	w := &s.diffWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	t.mu.Lock()
	delete(t.subs, sub)
	last := len(t.subs) == 0
	limit := 0
	for other := range t.subs {
		limit = max(limit, other.limit)
	}
	t.limit = limit
	t.mu.Unlock()
	if last {
		if w.trackers[t.id] == t {
			delete(w.trackers, t.id)
		}
		t.cancel()
	}
}

// end tells every watcher that the session has ended and stops the tracker.
// A later watcher starts a new one, which finds the session ended.
func (t *diffTracker) end() {
	w := &t.s.diffWatch
	w.mu.Lock()
	if w.trackers[t.id] == t {
		delete(w.trackers, t.id)
	}
	w.mu.Unlock()
	t.mu.Lock()
	for sub := range t.subs {
		sub.ended = true
		wakeUp(sub.notify)
	}
	t.mu.Unlock()
	t.cancel()
}

// diffTrigger reports whether an event of the session can mean its work
// changed, and whether the session has ended.
func diffTrigger(e session.Event) (changed, ended bool) {
	switch e := e.(type) {
	case session.AgentToolResultEvent:
		// A sub-agent works in the same workspace, so its tools count too.
		return coding.ToolMayChangeFiles(e.ToolID), false
	case session.CheckpointEvent, session.LifecycleEvent:
		return true, false
	case session.TurnEvent:
		return e.Phase == session.TurnEnded, false
	case session.StateChangeEvent:
		if e.Session != nil && e.Session.State.IsTerminal() {
			return false, true
		}
		return true, false
	default:
		return false, false
	}
}

// run follows the session's events until the session ends or the last
// watcher leaves.
func (t *diffTracker) run(ctx context.Context) {
	events, err := t.watch(ctx)
	if err != nil {
		t.log.Warn("cannot follow the session for its diff", "error", err)
		t.end()
		return
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	var burstStart time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	schedule := func() {
		now := time.Now()
		if burstStart.IsZero() {
			burstStart = now
		}
		wait := max(min(diffDebounce, burstStart.Add(diffMaxDelay).Sub(now)), 0)
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}
		timerC = timer.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.now:
			if t.compute(ctx) {
				return
			}
		case <-timerC:
			timerC, burstStart = nil, time.Time{}
			if t.compute(ctx) {
				return
			}
		case we, ok := <-events:
			if !ok {
				if ctx.Err() != nil {
					return
				}
				// The event stream closes when the session ends, and also
				// when this tracker fell behind it. Either way, look again.
				if events, err = t.watch(ctx); err != nil {
					t.log.Warn("cannot follow the session for its diff", "error", err)
					t.end()
					return
				}
				schedule()
				continue
			}
			changed, ended := diffTrigger(we.Event)
			if ended {
				t.end()
				return
			}
			if changed {
				schedule()
			}
		}
	}
}

// watch follows the session's live events, without its history.
func (t *diffTracker) watch(ctx context.Context) (<-chan session.WatchEvent, error) {
	return t.s.sessionMgr.Watch(ctx, t.id, math.MaxInt64)
}

// compute reads the session's diff and hands it to every watcher. It reports
// true when the session has ended and the tracker has stopped. A diff that
// cannot be read is skipped: the next change tries again.
func (t *diffTracker) compute(ctx context.Context) bool {
	sess, err := t.s.sessionMgr.Get(ctx, t.id)
	if err != nil {
		if ctx.Err() == nil {
			t.log.Warn("cannot read the session for its diff", "error", err)
		}
		return false
	}
	if sess.State.IsTerminal() {
		t.end()
		return true
	}
	t.mu.Lock()
	limit := t.limit
	t.mu.Unlock()
	if limit <= 0 {
		return false
	}
	resp, err := t.s.sessionDiff(ctx, sess, v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE, limit)
	if err != nil {
		if ctx.Err() == nil {
			t.log.Debug("session diff not available", "error", err)
		}
		return false
	}
	t.mu.Lock()
	t.latest, t.latestLimit = resp, limit
	for sub := range t.subs {
		sub.pending = resp
		wakeUp(sub.notify)
	}
	t.mu.Unlock()
	return false
}

// diffForWatcher cuts a shared diff to one watcher's limit. The shared
// message is never changed, because other watchers hold it too.
func diffForWatcher(resp *v1.GetSessionDiffResponse, limit int) *v1.GetSessionDiffResponse {
	diff, cut := cutDiff(resp.Diff, limit)
	if !cut {
		return resp
	}
	out := proto.Clone(resp).(*v1.GetSessionDiffResponse)
	out.Diff = diff
	out.Truncated = true
	return out
}

// WatchSessionDiff streams the session's diff: the current one first, then a
// new one each time the work changes. The stream ends when the session ends.
func (s *Service) WatchSessionDiff(ctx context.Context, req *v1.WatchSessionDiffRequest, stream kvarnv1connect.OrchestratorServiceWatchSessionDiffServerStream) error {
	const procedure = kvarnv1connect.OrchestratorServiceWatchSessionDiffProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return err
	}
	if sess.State.IsTerminal() {
		return connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	}
	limit := clampLimit(req.MaxBytes, defaultSessionDiffBytes, maxSessionDiffBytes)
	t, sub := s.subscribeDiff(sess.ID, limit)
	defer s.unsubscribeDiff(t, sub)

	lastSent := ""
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sub.notify:
		}
		t.mu.Lock()
		resp, ended := sub.pending, sub.ended
		sub.pending = nil
		t.mu.Unlock()
		if resp != nil && resp.Revision != lastSent {
			if err := stream.Send(diffForWatcher(resp, limit)); err != nil {
				return err
			}
			lastSent = resp.Revision
		}
		if ended {
			return nil
		}
	}
}
