package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/trust"
	"github.com/aholstenson/kvarn/internal/gitserve"
	"github.com/aholstenson/kvarn/internal/logging"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/scm"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/scm/mirror"
)

// The git endpoint of a chat serves the chat's host clone as the guest's
// "origin". Upload-pack advertises only the refs under
// refs/namespaces/<chatGitNamespace>/, so the guest sees
// refs/namespaces/origin/refs/heads/<branch> of the clone as the branch
// <branch>, and never the chat's own refs (HEAD, refs/kvarn/...).
const (
	chatGitNamespace = "origin"
	chatGitRefPrefix = "refs/namespaces/" + chatGitNamespace + "/refs/heads/"
)

// chatGitRefreshInterval is how long the result of a refresh stays fresh. git
// asks for the refs at the start of every fetch, pull, ls-remote and remote
// update, and an agent often runs several of them one after the other. In
// this interval they all get the refs of the last refresh, with no request
// to the forge, and a branch that a person pushed is still visible to the
// guest some seconds later. A failure is kept for the same time, so a guest
// cannot make the host ask a forge that is down as fast as it sends
// requests.
var chatGitRefreshInterval = 10 * time.Second

// chatGitRefreshTimeout bounds one refresh. A fetch of the whole history of
// a large branch from the forge, without a mirror, can take minutes.
const chatGitRefreshTimeout = 10 * time.Minute

// chatGitGuestFetchTimeout bounds the first `git fetch origin` in a new
// guest, in seconds.
const chatGitGuestFetchTimeout = 600

// chatRecentCommits is how many commit subjects an agent that commits gets
// as a sample of the repository's commit style.
const chatRecentCommits = 15

// chatGitRemote is the git endpoint of one chat. The run makes it once and
// keeps it for its life, across suspends and resumes, so that every VM of
// the chat gets the same handler and the same refresh state.
type chatGitRemote struct {
	s    *Service
	proj *project.Project
	// ctx is the run's context. A refresh runs on it and not on the context
	// of the request that started it, because other requests can wait for
	// the same refresh.
	ctx       context.Context
	clonePath string
	// baseBranch is the branch the chat merges from.
	baseBranch string
	// branch is the branch the chat's clone was made from: the base branch,
	// or the head branch of the pull request the chat continues.
	branch string
	// headBranch reads the head branch of the chat's pull request, or ""
	// when the chat has none yet. It is read again for each refresh, because
	// a submit can open a pull request at any time.
	headBranch func(ctx context.Context) (string, error)
	policy     trust.GuestGit
	log        *slog.Logger
	handler    http.Handler

	sf singleflight.Group
	mu sync.Mutex
	// last is when the newest refresh ended, and lastErr its error.
	last    time.Time
	lastErr error
	// succeeded is set once a refresh of this process succeeded.
	succeeded bool
	now       func() time.Time
}

// newChatGitRemote makes the git endpoint of a chat that keeps its work in
// clonePath. The policy comes from the chat's project over the host's
// [guest_git] section.
func (s *Service) newChatGitRemote(ctx context.Context, spec jobSpec, clonePath string, headBranch func(context.Context) (string, error), log *slog.Logger) *chatGitRemote {
	branch := spec.baseBranch
	if spec.pr != nil {
		branch = spec.pr.headBranch
	}
	g := &chatGitRemote{
		s:          s,
		proj:       spec.proj,
		ctx:        ctx,
		clonePath:  clonePath,
		baseBranch: spec.baseBranch,
		branch:     branch,
		headBranch: headBranch,
		policy:     trust.ResolveGuestGit(spec.proj, s.guestGit),
		log:        log.With("component", "chat_git"),
		now:        time.Now,
	}
	g.handler = gitserve.NewHandler(gitserve.Options{
		RepoDir:   clonePath,
		Namespace: chatGitNamespace,
		Refresh:   g.Refresh,
		Log:       g.log,
	})
	return g
}

// Handler serves the chat's clone to git in the guest, read only.
func (g *chatGitRemote) Handler() http.Handler {
	if g == nil {
		return nil
	}
	return g.handler
}

// Refresh brings the branches the guest may see up to date with the forge.
// Concurrent calls share one refresh, and a call within
// chatGitRefreshInterval of the end of a refresh gets that refresh's result
// and does not ask the forge. The refs that a failed refresh leaves are still
// served by the next request that does not fail.
func (g *chatGitRemote) Refresh(ctx context.Context) error {
	ch := g.sf.DoChan("refresh", func() (any, error) {
		g.mu.Lock()
		last, lastErr := g.last, g.lastErr
		g.mu.Unlock()
		if !last.IsZero() && g.now().Sub(last) < chatGitRefreshInterval {
			return nil, lastErr
		}
		rctx, cancel := context.WithTimeout(g.ctx, chatGitRefreshTimeout)
		defer cancel()
		start := time.Now()
		err := g.refresh(rctx)
		// A refresh that the run's end stopped says nothing about the forge,
		// so it is not kept.
		if g.ctx.Err() == nil {
			g.mu.Lock()
			g.last, g.lastErr = g.now(), err
			g.succeeded = g.succeeded || err == nil
			g.mu.Unlock()
		}
		if err != nil {
			return nil, err
		}
		g.log.Debug("chat git remote refreshed", "duration", logging.Elapsed(start))
		return nil, nil
	})
	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// refresh does one refresh: read the branch tips on the forge, fetch the
// allowed branches that moved into the namespace, remove the ones that are
// gone, and make sure the clone holds the merge base of the chat's work and
// its base branch.
func (g *chatGitRemote) refresh(ctx context.Context) error {
	fr, err := g.s.resolveForge(ctx, g.proj)
	if err != nil {
		return fmt.Errorf("resolve the forge: %w", err)
	}
	head := ""
	if g.headBranch != nil {
		if head, err = g.headBranch(ctx); err != nil {
			return fmt.Errorf("read the head branch: %w", err)
		}
	}

	var patterns []string
	if !g.policy.AllowAllBranches {
		for _, b := range g.allowedBranches(head) {
			patterns = append(patterns, "refs/heads/"+b)
		}
	}
	remote, err := lsRemoteHeads(ctx, fr.cloneURL, fr.creds, patterns)
	if err != nil {
		return err
	}
	want := remote
	if !g.policy.AllowAllBranches {
		want = map[string]string{}
		for _, b := range g.allowedBranches(head) {
			if sha, ok := remote[b]; ok {
				want[b] = sha
			}
		}
	}

	current, err := namespaceTips(ctx, g.clonePath)
	if err != nil {
		return err
	}
	moved := map[string]string{}
	for b, sha := range want {
		if current[b] != sha {
			moved[b] = sha
		}
	}
	if len(moved) > 0 {
		if err := g.fetch(ctx, fr, moved); err != nil {
			return err
		}
	}
	var gone []string
	for b := range current {
		if _, ok := want[b]; !ok {
			gone = append(gone, b)
		}
	}
	if err := deleteNamespaceRefs(ctx, g.clonePath, gone); err != nil {
		return err
	}
	if len(moved) > 0 || len(gone) > 0 {
		g.log.Info("chat git remote updated", "fetched", len(moved), "removed", len(gone))
	}
	g.mu.Lock()
	first := !g.succeeded
	g.mu.Unlock()

	if _, ok := want[g.baseBranch]; !ok {
		return &gitserve.PublicError{
			Message: fmt.Sprintf("kvarn: the base branch %q does not exist on the forge, so origin/%s cannot be served.",
				g.baseBranch, g.baseBranch),
			Err: fmt.Errorf("base branch %s not found on the forge", g.baseBranch),
		}
	}
	// A merge base that a refresh found stays, so only a moved branch or the
	// first refresh of this process needs the check.
	if first || len(moved) > 0 {
		g.ensureMergeBase(ctx, fr, want, head)
	}
	return nil
}

// allowedBranches are the branches the guest sees without AllowAllBranches:
// the base branch, the pull request's head branch and the project's default
// branch.
func (g *chatGitRemote) allowedBranches(head string) []string {
	seen := map[string]bool{}
	var out []string
	for _, b := range []string{g.baseBranch, head, g.proj.DefaultBranch} {
		if b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	return out
}

// fetch brings branches into the namespace of the clone: out of the mirror
// when the host has one, else straight from the forge.
func (g *chatGitRemote) fetch(ctx context.Context, fr *resolvedForge, tips map[string]string) error {
	start := time.Now()
	if g.s.repoMirror != nil {
		ref := mirror.Ref{
			Project:     g.proj.Name,
			URL:         fr.cloneURL,
			Credentials: fr.creds,
			Depth:       g.s.mirrorDepth(g.proj, resolveCloneDepth(g.proj), g.log),
		}
		if err := g.s.repoMirror.FetchBranchesInto(ctx, ref, tips, g.clonePath, chatGitRefPrefix); err != nil {
			return fmt.Errorf("fetch branches through the mirror: %w", err)
		}
	} else if err := fetchBranchesFrom(ctx, g.clonePath, fr.cloneURL, fr.creds, tips); err != nil {
		return err
	}
	g.log.Debug("fetched branches for the guest", "branches", len(tips),
		"mirror", g.s.repoMirror != nil, "duration", logging.Elapsed(start))
	return nil
}

// ensureMergeBase makes sure the clone holds a common ancestor of the chat's
// work and the base branch, so that `git merge origin/<base>` in the guest
// can find one. The clone is shallow, and the point where the branches parted
// can lie deeper than its depth. A failure is logged only: the refs are
// still correct, and the agent can still read and fetch them.
func (g *chatGitRemote) ensureMergeBase(ctx context.Context, fr *resolvedForge, tips map[string]string, head string) {
	base := chatGitRefPrefix + g.baseBranch
	work := g.workRef(ctx)
	ok, err := gitscm.HasMergeBase(ctx, g.clonePath, work, base)
	if err != nil {
		g.log.Warn("could not check the merge base of the chat and its base branch", "error", err)
		return
	}
	if ok {
		return
	}
	// The refs are named as the source has them. Each one's history is
	// completed, and the chat's history is on one of them.
	var refs []string
	for _, b := range []string{g.baseBranch, g.branch, head} {
		if _, present := tips[b]; present && b != "" && !containsString(refs, "refs/heads/"+b) {
			refs = append(refs, "refs/heads/"+b)
		}
	}
	if g.s.repoMirror != nil {
		ref := mirror.Ref{Project: g.proj.Name, URL: fr.cloneURL, Credentials: fr.creds}
		err = g.s.repoMirror.UnshallowFrom(ctx, ref, g.clonePath, refs)
	} else {
		err = gitscm.Unshallow(ctx, gitscm.UnshallowOpts{
			RepoDir:     g.clonePath,
			Source:      fr.cloneURL,
			Credentials: fr.creds,
			Refs:        refs,
		})
	}
	if err != nil {
		g.log.Warn("could not complete the history to reach the merge base", "error", err)
		return
	}
	if ok, err = gitscm.HasMergeBase(ctx, g.clonePath, work, base); err == nil && !ok {
		g.log.Warn("the chat and its base branch have no common ancestor", "base_branch", g.baseBranch)
	}
}

// workRef names the chat's work in the clone: the guest's head as the host
// last took it, else the clone's HEAD, which is the base commit until the
// first turn ends.
func (g *chatGitRemote) workRef(ctx context.Context) string {
	if _, err := gitscm.ResolveRef(ctx, g.clonePath, chatHeadRef); err == nil {
		return chatHeadRef
	}
	return "HEAD"
}

// populate runs the first refresh, before the first VM boots: the transfer
// then ships the branches in the clone, and the guest's first fetch only
// gets what changed since. A failure is logged only, because the guest
// fetches again.
func (g *chatGitRemote) populate(ctx context.Context) {
	if g == nil {
		return
	}
	if err := g.Refresh(ctx); err != nil {
		g.log.Warn("could not get the branches for the guest before the boot", "error", err)
	}
}

// lsRemoteHeads reads the branch tips on the forge. patterns limit the
// answer to those refs; nil reads every branch.
func lsRemoteHeads(ctx context.Context, url string, creds scm.CredentialSource, patterns []string) (map[string]string, error) {
	auth, err := gitscm.ResolveAuth(ctx, url, creds)
	if err != nil {
		return nil, fmt.Errorf("configure auth: %w", err)
	}
	defer auth.Close()
	out, err := gitscm.Run(ctx, gitscm.Cmd{
		Config:   auth.Config,
		Env:      auth.Env,
		Sub:      "ls-remote",
		Flags:    []string{"--heads"},
		Operands: append([]string{url}, patterns...),
	})
	if err != nil {
		return nil, fmt.Errorf("read the branches on the forge: %w", err)
	}
	tips := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if b, ok := strings.CutPrefix(fields[1], "refs/heads/"); ok {
			tips[b] = fields[0]
		}
	}
	return tips, nil
}

// namespaceTips returns the branches in the namespace of the clone.
func namespaceTips(ctx context.Context, clonePath string) (map[string]string, error) {
	out, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:      clonePath,
		Sub:      "for-each-ref",
		Flags:    []string{"--format=%(objectname) %(refname)"},
		Operands: []string{chatGitRefPrefix},
	})
	if err != nil {
		return nil, fmt.Errorf("list the branches served to the guest: %w", err)
	}
	tips := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		sha, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if b, ok := strings.CutPrefix(name, chatGitRefPrefix); ok {
			tips[b] = sha
		}
	}
	return tips, nil
}

// deleteNamespaceRefs removes branches from the namespace of the clone.
func deleteNamespaceRefs(ctx context.Context, clonePath string, branches []string) error {
	if len(branches) == 0 {
		return nil
	}
	var in strings.Builder
	for _, b := range branches {
		in.WriteString("delete " + chatGitRefPrefix + b + "\n")
	}
	if _, err := gitscm.Run(ctx, gitscm.Cmd{
		Dir:   clonePath,
		Sub:   "update-ref",
		Flags: []string{"--stdin"},
		Stdin: in.String(),
	}); err != nil {
		return fmt.Errorf("remove branches that the forge does not have: %w", err)
	}
	return nil
}

// chatGitFetchChunk is the largest number of refspecs one fetch gets, so a
// repository with thousands of branches stays below the command line limit.
const chatGitFetchChunk = 256

// fetchBranchesFrom fetches branches straight from the forge into the
// namespace of the clone.
func fetchBranchesFrom(ctx context.Context, clonePath, url string, creds scm.CredentialSource, tips map[string]string) error {
	branches := make([]string, 0, len(tips))
	for b := range tips {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	auth, err := gitscm.ResolveAuth(ctx, url, creds)
	if err != nil {
		return fmt.Errorf("configure auth: %w", err)
	}
	defer auth.Close()
	for start := 0; start < len(branches); start += chatGitFetchChunk {
		operands := []string{url}
		for _, b := range branches[start:min(start+chatGitFetchChunk, len(branches))] {
			operands = append(operands, "+refs/heads/"+b+":"+chatGitRefPrefix+b)
		}
		if _, err := gitscm.Run(ctx, gitscm.Cmd{
			Dir:      clonePath,
			Config:   auth.Config,
			Env:      auth.Env,
			Sub:      "fetch",
			Flags:    []string{"--no-tags"},
			Operands: operands,
		}); err != nil {
			return fmt.Errorf("fetch branches from the forge: %w", err)
		}
	}
	return nil
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// guestGitURL is the URL at which git in the guest reaches the chat's git
// endpoint. A sandbox can name another URL: a test sandbox runs its guest
// commands on the host, where the gateway address of a VM does not exist.
// An empty URL means that the sandbox has no endpoint.
func guestGitURL(sb Sandbox) string {
	if u, ok := sb.(interface{ GitRemoteURL() string }); ok {
		return u.GitRemoteURL()
	}
	return sandbox.GitRemoteURL()
}

// configureGuestRemote points the guest's origin at the chat's git endpoint
// and fetches from it once, so origin/<base> exists from the first turn. It
// runs after the checkout of a new VM; a VM resumed from a memory snapshot
// keeps the configuration it had. A failure is logged only: the chat still
// works, and the agent can fetch later.
func configureGuestRemote(ctx context.Context, sb Sandbox, log *slog.Logger) {
	url := guestGitURL(sb)
	runner := bareRunner(sb)
	if url == "" || runner == nil {
		return
	}
	dir := sb.GetWorkingDir()
	if err := sandbox.ConfigureRemote(ctx, runner, dir, url); err != nil {
		log.Warn("could not point the guest's origin at the git endpoint", "error", err)
		return
	}
	start := time.Now()
	// The plain Exec of the bare runner runs as the agent's user, so the
	// objects and refs the fetch writes belong to that user.
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"fetch", "--quiet", "--no-tags", "origin"},
		WorkingDir:     dir,
		TimeoutSeconds: chatGitGuestFetchTimeout,
	})
	switch {
	case err != nil:
		log.Warn("the guest's first fetch from origin failed", "error", err)
	case resp.ExitCode != 0:
		log.Warn("the guest's first fetch from origin failed",
			"exit_code", resp.ExitCode, "stderr", strings.TrimSpace(resp.Stderr))
	default:
		log.Debug("the guest fetched from origin", "duration", logging.Elapsed(start))
	}
}

// chatHeadBranch reads the head branch of the chat's pull request from the
// session record, as submitBase does, or "" when the chat has none yet.
func (r *interactiveRun) chatHeadBranch(ctx context.Context) (string, error) {
	sess, err := r.s.sessionMgr.Get(ctx, r.id)
	if err != nil {
		return "", err
	}
	if sess.PRRef != "" && sess.HeadBranch != "" {
		return sess.HeadBranch, nil
	}
	if r.spec.pr != nil {
		return r.spec.pr.headBranch, nil
	}
	return "", nil
}

// headBranchNews returns the head branch of the chat's pull request from the
// session record, for an agent that commits, or "" when there is none or it
// cannot be read. The caller compares it with convHeadBranch: a submit can
// open a pull request after the conversation started, and the agent must
// then learn the branch whose commits it must not rewrite. The record is
// durable, so no news is lost when the process stops: a conversation that is
// restored gets the branch in its system prompt and needs no notice.
func (r *interactiveRun) headBranchNews() string {
	if !r.syncsGit() {
		return ""
	}
	branch, err := r.chatHeadBranch(r.termCtx)
	if err != nil {
		r.log.Warn("could not read the chat's head branch", "error", err)
		return ""
	}
	return branch
}

// initGitRemote makes the chat's git endpoint. The clone path must be final.
func (r *interactiveRun) initGitRemote() {
	r.git = r.s.newChatGitRemote(r.ctx, r.spec, r.clonePath, r.chatHeadBranch, r.log)
}

// gitWork describes the chat's branches to an agent that commits, or is nil
// when the chat's mode does not write changes.
func (r *interactiveRun) gitWork() *agent.GitWork {
	if r.mode == nil || !r.mode.WritesChanges() {
		return nil
	}
	cg := &agent.GitWork{BaseBranch: r.spec.baseBranch}
	head, err := r.chatHeadBranch(r.termCtx)
	if err != nil {
		r.log.Warn("could not read the chat's head branch", "error", err)
	}
	cg.HeadBranch = head
	// The base branch as the guest sees it, else the commit the chat
	// started from.
	ref := chatGitRefPrefix + r.spec.baseBranch
	if _, err := gitscm.ResolveRef(r.termCtx, r.clonePath, ref); err != nil {
		ref = r.baseCommit
	}
	if ref != "" {
		subjects, err := gitscm.RecentSubjects(r.termCtx, r.clonePath, ref, chatRecentCommits)
		if err != nil && !errors.Is(err, context.Canceled) {
			r.log.Warn("could not read recent commits for the commit style", "error", err)
		}
		cg.RecentCommits = subjects
	}
	return cg
}
