package orchestrator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/repocontext"
	"github.com/aholstenson/kvarn/internal/boottime"
	"github.com/aholstenson/kvarn/internal/config/atomicfile"
	"github.com/aholstenson/kvarn/internal/config/limits"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
)

// Reasons recorded on the lifecycle events of an interactive session.
const (
	suspendReasonIdle        = "idle"
	suspendReasonRequested   = "requested"
	suspendReasonShutdown    = "shutdown"
	suspendReasonPressure    = "pressure"
	suspendReasonCertificate = "certificate"

	resumeReasonRequested = "requested"
	resumeReasonMessage   = "message"
	resumeReasonSubmit    = "submit"
)

// resumePriorityBoost raises the scheduler priority of a resume above the
// project's batch jobs, because a person waits for it. Aging in the scheduler
// is capped at the highest priority in the queue, so a batch job that waits
// long enough still reaches the resume's level and is not starved.
const resumePriorityBoost = 10

// finalCheckpointTimeout bounds the checkpoint a shutdown takes of a live
// session before its VM stops.
const finalCheckpointTimeout = 30 * time.Second

// suspendTimeout bounds the wait for commands in flight before a suspend.
// The loop suspends only between turns, so nothing should be in flight.
const suspendTimeout = 30 * time.Second

// Files in a session's snapshot directory. The provider owns vmSnapshotDir;
// the record next to it is the orchestrator's.
const (
	vmSnapshotDir      = "vm"
	snapshotRecordFile = "resume.json"
)

// suspendableSandbox is a sandbox whose VM can be saved to a memory snapshot
// and continued from it. *sandbox.Session is one.
type suspendableSandbox interface {
	Sandbox
	VM() *vm.VM
	PrepareSuspend(ctx context.Context) (*sandbox.ResumeState, error)
	CancelSuspend()
	VMGone()
	AfterResume(ctx context.Context, instance *vm.VM, conn *vm.RunnerConn) error
}

// SandboxReattacher takes over a VM that an earlier process suspended and
// this one resumed. Nil in ServiceOpts uses sandbox.Reattach.
type SandboxReattacher func(ctx context.Context, opts sandbox.ReattachOpts) (Sandbox, error)

func defaultReattacher(ctx context.Context, opts sandbox.ReattachOpts) (Sandbox, error) {
	return sandbox.Reattach(ctx, opts)
}

// parkedVM is a VM saved to a memory snapshot by this process, with the
// sandbox and the conversation that ran on it. AfterResume continues both, so
// the agent keeps its conversation in memory across the suspend.
type parkedVM struct {
	sandbox suspendableSandbox
	conv    agent.InteractiveConversation
}

// close gives up the parked VM: its snapshot is not used.
func (p *parkedVM) close() {
	if p == nil {
		return
	}
	if p.conv != nil {
		_ = p.conv.Close()
	}
	p.sandbox.Close()
}

// snapshotRecord is what a later process needs, beside the provider's
// snapshot, to take the VM over. It holds the bridge token, so it is written
// with mode 0600.
type snapshotRecord struct {
	State sandbox.ResumeState `json:"state"`
	// ProxyCAPEM is the egress proxy CA the guest trusts, so a resume can
	// tell when the provider replaced it.
	ProxyCAPEM []byte `json:"proxy_ca_pem,omitempty"`
	// ExtractBase is the clone commit whose tree the guest started from.
	ExtractBase string `json:"extract_base"`
	// Checkpoint is the checkpoint commit the stored conversation names.
	Checkpoint string `json:"checkpoint"`
	// Head is the guest's head commit the stored conversation names, or ""
	// for a chat that does not keep the guest's commits.
	Head string `json:"head,omitempty"`
	// Consistent is set when the VM's workspace and the stored conversation
	// are the same as the checkpoint. Only then can another process use the
	// snapshot with the stored conversation.
	Consistent  bool      `json:"consistent"`
	SuspendedAt time.Time `json:"suspended_at"`
	// PreviewShells are the preview shells the guest has open. A process
	// that resumes the snapshot starts the serve steps again in a shell of
	// its own, so it closes these.
	PreviewShells []string `json:"preview_shells,omitempty"`
}

// snapshotDir is the directory that holds the snapshot of a session.
func (s *Service) snapshotDir(sessionID string) string {
	return filepath.Join(s.interactive.SnapshotDir, sessionID)
}

func writeSnapshotRecord(dir string, rec *snapshotRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dir, snapshotRecordFile), data, 0o600)
}

func readSnapshotRecord(dir string) (*snapshotRecord, error) {
	data, err := os.ReadFile(filepath.Join(dir, snapshotRecordFile))
	if err != nil {
		return nil, err
	}
	var rec snapshotRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("decode snapshot record: %w", err)
	}
	return &rec, nil
}

// storedConversation is the form a session's conversation is stored in: the
// agent's state, the checkpoint commit the state belongs to, and which of the
// user's messages the state holds.
type storedConversation struct {
	Format     int    `json:"format"`
	Checkpoint string `json:"checkpoint"`
	// Head is the guest's HEAD commit that goes with Checkpoint, for a chat
	// that keeps the guest's commits. Checkpoint is then Head, or a commit on
	// top of it that holds the uncommitted changes. Format 3 adds it; it is
	// empty for a chat that does not keep the guest's commits.
	Head  string `json:"head,omitempty"`
	State []byte `json:"state"`
	// Consumed says which messages the agent has had: the job prompt, and
	// every user message through an event sequence. Format 2 adds it.
	Consumed *consumedMessages `json:"consumed,omitempty"`
}

// consumedMessages is how far the agent got through the user's messages. A
// message recorded after MessagesThrough never reached the agent, so a
// restored session runs it. That covers a message that waited in the mailbox
// of a process that stopped.
type consumedMessages struct {
	// Prompt is set once the job prompt has started a turn.
	Prompt bool `json:"prompt"`
	// MessagesThrough is the event sequence of the newest user message the
	// agent has had, as the start of a turn or injected into one.
	MessagesThrough int64 `json:"messages_through"`
}

// allConsumed is what a conversation stored without the marker counts as: it
// replays nothing, as before the marker existed.
var allConsumed = consumedMessages{Prompt: true, MessagesThrough: math.MaxInt64}

// Formats of a stored conversation. Format 1 has no Consumed and format 2
// no Head; both are still read. A version that does not know format 3 reads
// it as raw agent state, so a downgrade after a chat stored format 3 is not
// supported.
const (
	storedConversationFormat   = 3
	storedConversationFormatV2 = 2
	storedConversationFormatV1 = 1
)

// encodeConversation packs the agent's state with its checkpoint commit, the
// guest's head and the messages it holds, and compresses it. The state is
// mostly JSON text.
func encodeConversation(checkpoint, head string, state []byte, consumed consumedMessages) ([]byte, error) {
	data, err := json.Marshal(storedConversation{
		Format: storedConversationFormat, Checkpoint: checkpoint, Head: head, State: state, Consumed: &consumed,
	})
	if err != nil {
		return nil, err
	}
	return gzipBytes(data)
}

// decodedConversation is a stored conversation, read back.
type decodedConversation struct {
	checkpoint string
	// head is the guest's head, or "" when the stored form names none.
	head     string
	state    []byte
	consumed consumedMessages
}

// decodeConversation reads a stored conversation. A blob that is only the
// state gives an empty checkpoint; a blob without the marker of consumed
// messages counts as having consumed all of them; a blob without a head gives
// an empty head.
func decodeConversation(blob []byte) (decodedConversation, error) {
	zr, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return decodedConversation{}, fmt.Errorf("read the stored conversation: %w", err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return decodedConversation{}, fmt.Errorf("read the stored conversation: %w", err)
	}
	var stored storedConversation
	if json.Unmarshal(data, &stored) == nil && (stored.Format == storedConversationFormat ||
		stored.Format == storedConversationFormatV2 || stored.Format == storedConversationFormatV1) {
		out := decodedConversation{checkpoint: stored.Checkpoint, head: stored.Head, state: stored.State, consumed: allConsumed}
		if stored.Consumed != nil {
			out.consumed = *stored.Consumed
		}
		return out, nil
	}
	return decodedConversation{state: data, consumed: allConsumed}, nil
}

// proxyCAOf returns the egress proxy CA the sandbox's VM trusts, or nil when
// that is not known.
func proxyCAOf(sb Sandbox) []byte {
	ssb, ok := sb.(suspendableSandbox)
	if !ok {
		return nil
	}
	if instance := ssb.VM(); instance != nil {
		return instance.ProxyCAPEM
	}
	return nil
}

func certNotAfter(certPEM []byte) time.Time {
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return time.Time{}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}
	}
	return cert.NotAfter
}

// suspend saves the session's VM and gives its capacity back. It runs on the
// loop, so no turn, submit or delivery preparation runs at the same time. It
// does nothing unless the session waits for input with nothing queued.
//
// A memory snapshot is tried first when the provider can make one. When it
// cannot, the VM is destroyed and a resume boots a fresh VM from the
// checkpoint commit, which persist keeps current.
func (r *interactiveRun) suspend(reason string) {
	s, log := r.s, r.log
	r.mu.Lock()
	if r.suspended || r.sandbox == nil || r.hasWork() {
		// Not idle after all: the idle clock starts again.
		r.suspendPending = false
		r.idleSince = time.Now()
		r.mu.Unlock()
		return
	}
	if minIdle := s.suspendMinIdle(reason); minIdle > 0 && time.Since(r.idleSince) < minIdle {
		// A person looked at the chat's preview after the policy asked for
		// the suspend, which moved the idle clock on.
		r.suspendPending = false
		r.mu.Unlock()
		return
	}
	sb, conv, lease := r.sandbox, r.conv, r.lease
	extractBase := r.extractBase
	r.mu.Unlock()

	// Nothing may route into a VM that is about to stop, and a bring-up in
	// progress must not run guest commands across the suspend.
	r.detachPreview()

	start := time.Now()
	log = log.With("reason", reason)
	log.Info("suspending interactive session")
	s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateSuspending, "Suspending the VM")

	// The newest turn is already stored, unless a write failed. Storing it
	// again costs one extraction and keeps the stored pair current.
	checkpoint, err := r.persist(r.termCtx, "kvarn: checkpoint before suspend")
	consistent := err == nil
	r.mu.Lock()
	if !consistent {
		checkpoint = r.checkpoint
	}
	head := r.head
	r.mu.Unlock()
	if !r.syncsGit() {
		head = ""
	}

	method := session.LifecycleCheckpoint
	var snapErr error
	vmGone := false
	suspender, canSnapshot := s.provider.(vm.Suspender)
	ssb, isSuspendable := sb.(suspendableSandbox)
	switch {
	case !canSnapshot:
		snapErr = vm.ErrSnapshotUnsupported
	case !isSuspendable || ssb.VM() == nil:
		snapErr = fmt.Errorf("%w: the sandbox cannot be suspended", vm.ErrSnapshotUnsupported)
	default:
		var err error
		vmGone, err = r.snapshot(suspender, ssb, &snapshotRecord{
			ExtractBase:   extractBase,
			Checkpoint:    checkpoint,
			Head:          head,
			Consistent:    consistent,
			PreviewShells: r.previewShells(),
		})
		if err == nil {
			method = session.LifecycleMemorySnapshot
		} else {
			snapErr = err
		}
	}

	r.mu.Lock()
	r.sandbox, r.conv, r.lease, r.checkpointer = nil, nil, nil, nil
	r.caNotAfter = time.Time{}
	if method == session.LifecycleMemorySnapshot {
		r.parked = &parkedVM{sandbox: ssb, conv: conv}
	}
	r.suspended = true
	r.suspendPending = false
	r.mu.Unlock()

	if method != session.LifecycleMemorySnapshot {
		if snapErr != nil && !errors.Is(snapErr, vm.ErrSnapshotUnsupported) {
			log.Warn("memory snapshot failed; the session resumes from its checkpoint", "error", snapErr)
		}
		if vmGone {
			ssb.VMGone()
		}
		if conv != nil {
			_ = conv.Close()
		}
		sb.Close()
		r.forgetSnapshot()
	}
	lease.Release()

	duration := time.Since(start)
	s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateSuspended, "Suspended ("+reason+")")
	event := session.LifecycleEvent{
		SessionID: r.id, Phase: session.LifecycleSuspended, Method: method, Duration: duration, Reason: reason,
	}
	if snapErr != nil {
		event.Error = snapErr.Error()
	}
	s.sessionMgr.EmitEvent(r.termCtx, r.id, event)
	log.Info("interactive session suspended", "method", method, "duration", duration)
}

// snapshot saves the VM into the session's snapshot directory. It reports
// whether the VM is gone, which is the case after a success and after an
// error that wraps vm.ErrDestroyedDuringSuspend. After any other error the
// VM runs on, but the caller destroys it all the same: a suspend gives the
// capacity back whatever happens.
func (r *interactiveRun) snapshot(suspender vm.Suspender, sb suspendableSandbox, rec *snapshotRecord) (bool, error) {
	s := r.s
	ctx, cancel := context.WithTimeout(r.termCtx, suspendTimeout)
	defer cancel()

	state, err := sb.PrepareSuspend(ctx)
	if err != nil {
		return false, err
	}
	instance := sb.VM()
	dir := s.snapshotDir(r.id)
	if err := os.RemoveAll(dir); err != nil {
		sb.CancelSuspend()
		return false, fmt.Errorf("clear the snapshot directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		sb.CancelSuspend()
		return false, fmt.Errorf("create the snapshot directory: %w", err)
	}

	err = suspender.Suspend(ctx, instance.ID, filepath.Join(dir, vmSnapshotDir))
	switch {
	case errors.Is(err, vm.ErrDestroyedDuringSuspend):
		_ = os.RemoveAll(dir)
		return true, err
	case err != nil:
		sb.CancelSuspend()
		_ = os.RemoveAll(dir)
		return false, err
	}
	sb.VMGone()

	rec.State = *state
	rec.ProxyCAPEM = instance.ProxyCAPEM
	rec.SuspendedAt = time.Now().UTC()
	if err := writeSnapshotRecord(dir, rec); err != nil {
		// This process can still resume the VM; a later one cannot, and
		// falls back to the checkpoint.
		r.log.Warn("could not write the snapshot record", "error", err)
	}
	if err := r.recordSnapshot(dir); err != nil {
		r.log.Warn("could not record the snapshot", "error", err)
	}
	return true, nil
}

// recordSnapshot names the snapshot directory in the session's record.
func (r *interactiveRun) recordSnapshot(dir string) error {
	info := &session.SuspendInfo{SessionID: r.id}
	if prev, err := r.s.sessionMgr.GetSuspendInfo(r.termCtx, r.id); err == nil {
		info = prev
	}
	info.SnapshotDir = dir
	return r.s.sessionMgr.SaveSuspendInfo(r.termCtx, info)
}

// forgetSnapshot deletes the session's snapshot and clears it from the
// record, so the next resume boots from the checkpoint.
func (r *interactiveRun) forgetSnapshot() {
	_ = os.RemoveAll(r.s.snapshotDir(r.id))
	info, err := r.s.sessionMgr.GetSuspendInfo(r.termCtx, r.id)
	if err != nil || info.SnapshotDir == "" {
		return
	}
	_ = os.RemoveAll(info.SnapshotDir)
	info.SnapshotDir = ""
	if err := r.s.sessionMgr.SaveSuspendInfo(r.termCtx, info); err != nil {
		r.log.Warn("could not clear the snapshot from the record", "error", err)
	}
}

// ensureLive resumes the session when it is suspended.
func (r *interactiveRun) ensureLive(reason string) error {
	r.mu.Lock()
	suspended := r.suspended
	r.mu.Unlock()
	if !suspended {
		return nil
	}
	return r.resume(reason)
}

// resume gets the suspended session a VM again: from its memory snapshot when
// there is one that works, otherwise by a cold boot from the checkpoint
// commit. A failure leaves the session suspended and says why.
func (r *interactiveRun) resume(reason string) error {
	s, log := r.s, r.log.With("reason", reason)
	start := time.Now()
	log.Info("resuming interactive session")
	s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateResuming, "Resuming")

	timing := boottime.New()
	priority := jobPriority(r.spec.proj, r.mode.Name) + resumePriorityBoost
	stopAdmission := timing.Measure(boottime.Admission)
	lease, err := s.acquireRunLease(r.ctx, r.spec, r.cfg, r.mode.Name, priority, session.StateResuming, log)
	stopAdmission()
	if err != nil {
		return r.resumeFailed(err)
	}

	method := session.LifecycleCheckpoint
	var snapErr error
	if dir := r.snapshotToUse(); dir != "" {
		if err := r.resumeSnapshot(dir, lease, timing); err == nil {
			method = session.LifecycleMemorySnapshot
			// The guest has moved on from the snapshot, so what is left of it
			// is stale.
			r.forgetSnapshot()
		} else {
			snapErr = err
			if r.ctx.Err() == nil {
				log.Warn("memory snapshot did not resume; booting from the checkpoint", "error", err)
			}
		}
	}
	if method != session.LifecycleMemorySnapshot {
		r.mu.Lock()
		parked := r.parked
		r.parked = nil
		r.mu.Unlock()
		parked.close()
		r.forgetSnapshot()
		if r.ctx.Err() != nil {
			lease.Release()
			return r.ctx.Err()
		}
		if err := r.rehydrate(lease, timing); err != nil {
			return r.resumeFailed(err)
		}
	}

	r.mu.Lock()
	r.suspended = false
	r.idleSince = time.Now()
	r.mu.Unlock()
	duration := time.Since(start)
	event := session.LifecycleEvent{
		SessionID: r.id, Phase: session.LifecycleResumed, Method: method, Duration: duration, Reason: reason,
	}
	if snapErr != nil {
		event.Error = snapErr.Error()
	}
	s.sessionMgr.EmitEvent(r.termCtx, r.id, event)
	log.Info("interactive session resumed", "method", method, "duration", duration)
	// A cold resume keeps the phases of a snapshot that did not resume, which
	// is time the person waited too.
	kind := boottime.KindColdResume
	if method == session.LifecycleMemorySnapshot {
		kind = boottime.KindSnapshotResume
	}
	s.reportBoot(r.termCtx, r.id, r.spec.proj.Name, kind, timing, log)
	return nil
}

// resumeFailed records a resume that got no VM. The session stays suspended.
func (r *interactiveRun) resumeFailed(err error) error {
	if r.ctx.Err() != nil {
		return err
	}
	r.log.Error("could not resume the session", "error", err)
	r.s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateSuspended, "Resume failed: "+err.Error())
	return err
}

// snapshotToUse returns the snapshot directory a resume should try, or "".
// A snapshot needs a provider that can resume it, and one made by another
// process also needs its record and a stored conversation that matches it.
// For a chat that keeps the guest's commits, that record must name a head.
func (r *interactiveRun) snapshotToUse() string {
	if _, ok := r.s.provider.(vm.Suspender); !ok {
		return ""
	}
	info, err := r.s.sessionMgr.GetSuspendInfo(r.termCtx, r.id)
	if err != nil || info.SnapshotDir == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(info.SnapshotDir, vmSnapshotDir)); err != nil {
		return ""
	}
	r.mu.Lock()
	parked := r.parked
	r.mu.Unlock()
	if parked == nil && r.syncsGit() {
		// A record with no head is from a version that did not keep the
		// guest's commits: its guest has no origin remote for the chat's git
		// endpoint, and its HEAD is not the head the host knows. A cold
		// resume builds the guest again from the stored head.
		if rec, err := readSnapshotRecord(info.SnapshotDir); err == nil && rec.Head == "" {
			r.log.Info("the snapshot predates the guest's own commits; resuming from the checkpoint")
			return ""
		}
	}
	return info.SnapshotDir
}

// resumeSnapshot resumes the VM saved in dir and attaches it. On failure it
// gives back everything it took except the lease. timing receives the
// phases.
func (r *interactiveRun) resumeSnapshot(dir string, lease scheduler.Lease, timing *boottime.Timeline) error {
	s, log := r.s, r.log
	ctx := r.ctx
	suspender := s.provider.(vm.Suspender)

	r.mu.Lock()
	parked := r.parked
	prevCA := r.proxyCA
	extractBase := r.extractBase
	r.mu.Unlock()
	var rec *snapshotRecord
	if parked == nil {
		var err error
		if rec, err = readSnapshotRecord(dir); err != nil {
			return fmt.Errorf("read the snapshot record: %w", err)
		}
		if !rec.Consistent {
			return errors.New("the snapshot is newer than the stored conversation")
		}
		prevCA, extractBase = rec.ProxyCAPEM, rec.ExtractBase
	}

	network, err := s.resumeNetwork(ctx, r.spec, r.cfg, r.git.Handler(), log)
	if err != nil {
		return err
	}
	tail := sandbox.NewConsoleTail()
	stopRestore := timing.Measure(boottime.SnapshotRestore)
	instance, conn, err := suspender.Resume(ctx, filepath.Join(dir, vmSnapshotDir), vm.ResumeOpts{
		OnConsoleOutput: func(output string) {
			tail.Add(output)
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.ConsoleOutputEvent{SessionID: r.id, Output: output})
		},
		Network: network,
	})
	stopRestore()
	if err != nil {
		return fmt.Errorf("resume the VM: %w", err)
	}
	// The runner registers again after a restore, and this phase includes
	// the restore of the conversation of a reattached session.
	stopConnect := timing.Measure(boottime.RunnerConnect)

	var sb Sandbox
	var conv agent.InteractiveConversation
	if parked != nil {
		r.mu.Lock()
		r.parked = nil
		r.mu.Unlock()
		if err := parked.sandbox.AfterResume(ctx, instance, conn); err != nil {
			// The sandbox holds the resumed VM now, so closing it destroys
			// that VM.
			parked.close()
			return fmt.Errorf("reconnect to the resumed VM: %w", err)
		}
		sb, conv = parked.sandbox, parked.conv
	} else {
		reattach := s.reattach
		if reattach == nil {
			reattach = defaultReattacher
		}
		reattached, err := reattach(ctx, sandbox.ReattachOpts{
			Provider:      s.provider,
			Instance:      instance,
			Conn:          conn,
			State:         rec.State,
			Registry:      s.registry,
			BridgeHandler: s.bridgeHandler,
		})
		if err != nil {
			return fmt.Errorf("take over the resumed VM: %w", err)
		}
		stored, err := r.loadConversation()
		if err == nil && stored.checkpoint != rec.Checkpoint {
			err = errors.New("the stored conversation does not match the snapshot")
		}
		if err == nil {
			conv, err = r.restoreConversation(reattached, stored.state)
		}
		if err != nil {
			reattached.Close()
			return err
		}
		sb = reattached
	}

	stopConnect()
	if bp, ok := sb.(interface{ BareProxy() *sandbox.BridgeProxy }); ok && bp.BareProxy() != nil {
		bp.BareProxy().AttachConsole(tail)
	}
	// A provider replaces a CA that is close to its end, and the guest must
	// trust the new one before its next TLS connection.
	if len(instance.ProxyCAPEM) > 0 && !bytes.Equal(instance.ProxyCAPEM, prevCA) {
		stopCA := timing.Measure(boottime.GuestConfig)
		err := sandbox.InstallProxyCA(ctx, bareRunner(sb), instance.ProxyCAPEM)
		stopCA()
		if err != nil {
			_ = conv.Close()
			sb.Close()
			return fmt.Errorf("install the new proxy CA: %w", err)
		}
	}

	r.mu.Lock()
	r.extractBase = extractBase
	if rec != nil {
		// The guest's repository is the one of the snapshot, so its head is
		// the one the record names.
		r.checkpoint = rec.Checkpoint
		if rec.Head != "" {
			r.head = rec.Head
		}
	}
	r.mu.Unlock()
	r.attach(sb, lease, conv)
	// The serve steps ran in the guest across the snapshot. A VM of this
	// process only needs its ready checks; a VM another process suspended
	// sends their output and exits to nobody here, so they start again.
	if parked != nil {
		r.startPreview(sb, previewRecheck)
	} else {
		r.adoptPreviewShells(sb, rec.PreviewShells)
		r.startPreview(sb, previewRestart)
	}
	return nil
}

// bareRunner is the runner of the VM itself, outside any container a step
// wraps itself in.
func bareRunner(sb Sandbox) sandbox.RunnerProxy {
	if b, ok := sb.(interface{ BareRunner() sandbox.RunnerProxy }); ok {
		if runner := b.BareRunner(); runner != nil {
			return runner
		}
	}
	return sb.GetRunner()
}

// rehydrate boots a fresh VM from the checkpoint commit the stored
// conversation names, runs the setup steps and restores the conversation on
// it. It takes over lease, and gives it back when it fails. timing receives
// the boot phases.
func (r *interactiveRun) rehydrate(lease scheduler.Lease, timing *boottime.Timeline) error {
	s, log := r.s, r.log
	ia, ok := s.agent.(agent.InteractiveAgent)
	if !ok {
		lease.Release()
		return errors.New("the configured agent cannot hold interactive sessions")
	}

	r.mu.Lock()
	checkpoint, head := r.checkpoint, r.head
	r.mu.Unlock()
	stored, err := r.loadConversation()
	state := stored.state
	switch {
	case errors.Is(err, session.ErrTranscriptNotFound):
		// No turn has been stored yet, so the agent starts afresh from the
		// base commit.
		state, checkpoint, head = nil, r.baseCommit, r.baseCommit
	case err != nil:
		lease.Release()
		return err
	case stored.checkpoint != "":
		checkpoint, head = stored.checkpoint, stored.head
		if head == "" {
			head = r.legacyHead(r.termCtx)
		}
	}

	// The guest starts from the commit the clone's HEAD names, so the clone's
	// HEAD and worktree must be exactly that commit before they are shipped:
	// the checkpoint, or for a chat that keeps the guest's commits the head,
	// with the uncommitted changes put back after the checkout. A checkpoint
	// made after the stored conversation is dropped here: the agent does not
	// know about it.
	boot, wip := checkpoint, ""
	if r.syncsGit() {
		boot = head
		if checkpoint != head {
			wip = checkpoint
		}
		if err := setChatRefs(r.termCtx, r.clonePath, head, wip); err != nil {
			lease.Release()
			return err
		}
		if err := setStoredRefs(r.termCtx, r.clonePath, head, wip); err != nil {
			lease.Release()
			return err
		}
	}
	if err := gitscm.ResetWorktree(r.termCtx, r.clonePath, boot); err != nil {
		lease.Release()
		return err
	}
	if err := gitscm.SetRef(r.termCtx, r.clonePath, "HEAD", boot); err != nil {
		lease.Release()
		return err
	}

	files, err := r.sessionAttachments()
	if err != nil {
		lease.Release()
		return err
	}
	prep, err := s.prepareRun(r.ctx, r.spec, prepareOpts{
		cloneDir:     r.clonePath,
		modeName:     r.mode.Name,
		userDefaults: s.loadUserDefaults(r.ctx, log),
		noMerge:      true,
		git:          r.git,
		rehydrate: &rehydrateOpts{
			cfg:         r.cfg,
			lease:       lease,
			attachments: files,
			wip:         wip,
		},
		timing: timing,
	}, log)
	if err != nil {
		return err
	}

	var conv agent.InteractiveConversation
	if state == nil {
		conv, err = ia.StartInteractive(r.ctx, r.agentContext(prep.sandbox, r.spec.userPrompt, nil), agent.InteractiveOptions{})
	} else {
		conv, err = r.restoreConversation(prep.sandbox, state)
	}
	if err != nil {
		prep.sandbox.Close()
		prep.lease.Release()
		return fmt.Errorf("agent: %w", err)
	}

	r.mu.Lock()
	r.checkpoint = checkpoint
	r.extractBase = checkpoint
	if r.syncsGit() {
		r.head = head
	}
	r.mu.Unlock()
	if err := r.saveSuspendInfo(); err != nil {
		log.Warn("failed to record the checkpoint", "error", err)
	}
	r.attach(prep.sandbox, prep.lease, conv)
	r.startPreview(prep.sandbox, previewFresh)
	return nil
}

// loadConversation reads the stored conversation, the checkpoint commit it
// belongs to and the messages it holds.
func (r *interactiveRun) loadConversation() (decodedConversation, error) {
	blob, err := r.s.sessionMgr.GetTranscript(r.termCtx, r.id)
	if err != nil {
		return decodedConversation{}, err
	}
	return decodeConversation(blob)
}

// restoreConversation opens the stored conversation on a sandbox.
func (r *interactiveRun) restoreConversation(sb Sandbox, state []byte) (agent.InteractiveConversation, error) {
	ia, ok := r.s.agent.(agent.InteractiveAgent)
	if !ok {
		return nil, errors.New("the configured agent cannot hold interactive sessions")
	}
	return ia.RestoreInteractive(r.ctx, r.agentContext(sb, r.spec.userPrompt, nil), state, agent.InteractiveOptions{})
}

// sessionAttachments lists every file the session has delivered to the VM:
// the job's own and those of every later message. A file sent again under
// the same name replaces the earlier one, as it did in the guest.
func (r *interactiveRun) sessionAttachments() ([]session.Attachment, error) {
	byName := map[string]int{}
	var out []session.Attachment
	add := func(a session.Attachment) {
		if i, ok := byName[a.Name]; ok {
			out[i] = a
			return
		}
		byName[a.Name] = len(out)
		out = append(out, a)
	}
	for _, a := range r.spec.attachments {
		add(a)
	}
	err := r.s.eachEvent(r.termCtx, r.id, func(_ int64, e session.Event) {
		if m, ok := e.(session.UserMessageEvent); ok {
			for _, a := range m.Attachments {
				add(a)
			}
		}
	})
	return out, err
}

// eachEvent calls fn with every recorded event of a session and its
// sequence, oldest first.
func (s *Service) eachEvent(ctx context.Context, sessionID string, fn func(int64, session.Event)) error {
	var after int64
	for {
		events, err := s.sessionMgr.ListEvents(ctx, sessionID, after, 500)
		if err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		for _, we := range events {
			fn(we.Seq, we.Event)
			after = we.Seq
		}
	}
}

// restoreRun builds the run of an interactive session that has no run in
// this process, from what the store and the host hold: the record of its
// work, its conversation and its spend. This is the case for every live
// session after a restart, which startup reconciliation has suspended. The
// run starts suspended; the first command that needs a VM resumes it.
func (s *Service) restoreRun(ctx context.Context, sessionID string) (*interactiveRun, error) {
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	s.runningMu.Lock()
	job, ok := s.running[sessionID]
	s.runningMu.Unlock()
	if ok {
		if job.run == nil {
			return nil, errSessionStarting
		}
		return job.run, nil
	}
	if s.shutdownCtx.Err() != nil {
		return nil, errRunClosing
	}

	sess, err := s.sessionMgr.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess.State.IsTerminal() || sess.State == session.StatePending {
		return nil, fmt.Errorf("session %s is %s", sess.ID, sess.State)
	}
	spec, err := s.resolveSpec(ctx, sess)
	if err != nil {
		return nil, err
	}

	s.jobsWG.Add(1)
	rootCtx, cancel := s.beginJob(sess.ID, sess.ProjectName)
	r := s.newInteractiveRun(rootCtx, cancel, spec)
	if err := r.restoreDurable(sess); err != nil {
		s.endJob(sess.ID)
		cancel(nil)
		s.jobsWG.Done()
		return nil, err
	}
	s.registerRun(r)
	r.log.Info("interactive session restored from the store", "state", sess.State)
	go func() {
		defer s.jobsWG.Done()
		defer s.endJob(r.id)
		defer cancel(nil)
		r.loop()
		r.teardown()
	}()
	return r, nil
}

// errSessionStarting is a session whose run is registered but not ready yet.
var errSessionStarting = errors.New("the session is still starting")

// restoreDurable fills the run's durable half from the store and the host
// clone. The config is read from the session's base commit, as at the start:
// the agent may have changed kvarn.yml in its work, and that change must not
// widen what its own VM may do.
func (r *interactiveRun) restoreDurable(sess *session.Session) error {
	s, ctx, log := r.s, r.ctx, r.log
	info, err := s.sessionMgr.GetSuspendInfo(ctx, r.id)
	if err != nil {
		return fmt.Errorf("the session has no work on this host: %w", err)
	}
	if info.ClonePath != "" {
		r.clonePath = info.ClonePath
	}
	if info.BaseCommit == "" {
		return errors.New("the session never got as far as its first VM")
	}
	r.baseCommit = info.BaseCommit
	r.checkpoint = info.CheckpointCommit
	if r.checkpoint == "" {
		r.checkpoint = r.baseCommit
	}
	r.extractBase = r.checkpoint
	// A record without a head is of a chat whose guest made no commits of
	// its own: its workspace is the checkpoint on top of what it submitted.
	r.head = info.HeadCommit
	if r.head == "" {
		r.head = r.legacyHead(ctx)
	}

	cfg, rc, err := loadBaseConfig(ctx, r.clonePath, r.baseCommit)
	if err != nil {
		return err
	}
	modeName := r.spec.modeName
	if modeName == "" {
		modeName = sess.Mode
	}
	mode, err := resolveRunMode(cfg, modeName, r.spec.modeSpec)
	if err != nil {
		return err
	}
	fr, err := s.resolveForge(ctx, r.spec.proj)
	if err != nil {
		return err
	}
	userDefaults := s.loadUserDefaults(ctx, log)
	r.cfg, r.rc, r.mode, r.fr = cfg, rc, mode, fr
	r.previewSites = s.chatPreviewPlanFor(r.spec, cfg, log).sites
	r.log = log.With("mode", mode.Name)
	r.prBehavior = s.resolvePRBehavior(ctx, r.spec.proj, fr.cfg, cfg, userDefaults, mode.Name, log)
	r.costLimits = limits.ResolveInteractive(r.spec.proj, userDefaults, mode.Name)
	r.applyRaisedBudget(sess)
	r.branch = r.spec.baseBranch
	if r.spec.pr != nil {
		r.branch = r.spec.pr.headBranch
	}
	r.setTracker(r.newTracker(sess.Cost))

	// The conversation says which messages the agent has had. Without one,
	// the process stopped before it stored the first turn, and the agent has
	// had nothing.
	switch stored, err := r.loadConversation(); {
	case errors.Is(err, session.ErrTranscriptNotFound):
	case err != nil:
		return err
	default:
		r.consumed = stored.consumed
		// The record can lag behind the conversation, which names the
		// newest pair.
		if stored.checkpoint != "" {
			r.checkpoint, r.extractBase = stored.checkpoint, stored.checkpoint
			r.head = stored.head
			if r.head == "" {
				r.head = r.legacyHead(ctx)
			}
		}
	}

	// The turn count goes on from the last turn recorded. The requests the
	// next submit quotes are every message, unless the session has a pull
	// request already: which of them it carries is not known here.
	if sess.PRRef == "" {
		r.requests = []chatRequest{{seq: 0, text: r.spec.userPrompt}}
	}
	var unanswered []session.UserMessageEvent
	var unansweredSeqs []int64
	err = s.eachEvent(ctx, r.id, func(seq int64, e session.Event) {
		switch e := e.(type) {
		case session.TurnEvent:
			r.turn = max(r.turn, e.Turn)
		case session.UserMessageEvent:
			if sess.PRRef == "" {
				r.requests = append(r.requests, chatRequest{seq: seq, text: e.Text})
			}
			if seq > r.consumed.MessagesThrough {
				unanswered = append(unanswered, e)
				unansweredSeqs = append(unansweredSeqs, seq)
			}
		}
	})
	if err != nil {
		return err
	}

	// A message that waited in the mailbox of a process that stopped never
	// reached the agent. It runs now, in the order it was sent, after the
	// job prompt when that never ran either.
	if !r.consumed.Prompt {
		files, err := loadAttachments(ctx, s.sessionMgr, r.spec.attachments, nil)
		if err != nil {
			return err
		}
		r.queue = append(r.queue, runCommand{kind: commandMessage, prompt: true, text: r.spec.userPrompt, files: files})
	}
	for i, m := range unanswered {
		files, err := loadAttachments(ctx, s.sessionMgr, m.Attachments, nil)
		if err != nil {
			return err
		}
		r.queue = append(r.queue, runCommand{kind: commandMessage, seq: unansweredSeqs[i], text: m.Text, files: files})
	}
	if len(r.queue) > 0 {
		log.Info("running the messages the session had not answered", "count", len(r.queue))
	}
	r.initGitRemote()
	r.started = true
	r.suspended = true
	return nil
}

// hasUnanswered reports whether a session has a message its agent never had:
// the job prompt, or a user message recorded after the newest one the stored
// conversation holds.
func (s *Service) hasUnanswered(ctx context.Context, sessionID string) (bool, error) {
	consumed := consumedMessages{}
	blob, err := s.sessionMgr.GetTranscript(ctx, sessionID)
	switch {
	case errors.Is(err, session.ErrTranscriptNotFound):
	case err != nil:
		return false, err
	default:
		stored, err := decodeConversation(blob)
		if err != nil {
			return false, err
		}
		consumed = stored.consumed
	}
	if !consumed.Prompt {
		return true, nil
	}
	found := false
	err = s.eachEvent(ctx, sessionID, func(seq int64, e session.Event) {
		if _, ok := e.(session.UserMessageEvent); ok && seq > consumed.MessagesThrough {
			found = true
		}
	})
	return found, err
}

// answerPendingChats restores, after a restart, every interactive session
// that has a message its agent never had, so that message runs without
// waiting for the user to touch the session again. The user sent it and
// waits for the answer.
func (s *Service) answerPendingChats(ctx context.Context) {
	if s.sessionMgr == nil {
		return
	}
	sessions, err := s.sessionMgr.List(ctx, session.SessionFilter{ActiveOnly: true})
	if err != nil {
		slog.Warn("could not list the sessions to answer after a restart", "error", err)
		return
	}
	for _, sess := range sessions {
		if !sess.Interactive || sess.State == session.StatePending || s.interactiveRunFor(sess.ID) != nil {
			continue
		}
		pending, err := s.hasUnanswered(ctx, sess.ID)
		if err != nil || !pending {
			continue
		}
		if _, err := s.restoreRun(ctx, sess.ID); err != nil {
			slog.Warn("could not restore a session to answer its messages", "session_id", sess.ID, "error", err)
			continue
		}
		slog.Info("restored a session to answer the messages it had not answered", "session_id", sess.ID)
	}
}

// loadBaseConfig reads kvarn.yml and the repository context at the session's
// base commit, from a throwaway copy of the host clone.
func loadBaseConfig(ctx context.Context, clonePath, base string) (*projconfig.Config, *repocontext.RepoContext, error) {
	tmp, err := os.MkdirTemp(filepath.Dir(clonePath), ".config-")
	if err != nil {
		return nil, nil, fmt.Errorf("read the session's config: %w", err)
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "repo")
	if err := gitscm.CopyRepo(ctx, clonePath, dir); err != nil {
		return nil, nil, fmt.Errorf("read the session's config: %w", err)
	}
	if err := gitscm.ResetWorktree(ctx, dir, base); err != nil {
		return nil, nil, fmt.Errorf("read the session's config: %w", err)
	}
	cfg, err := projconfig.Load(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("load project config: %w", err)
	}
	rc, err := repocontext.Load(dir)
	if err != nil {
		rc = &repocontext.RepoContext{}
	}
	return cfg, rc, nil
}
