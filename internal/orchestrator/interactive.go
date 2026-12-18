package orchestrator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/agent/cost"
	"github.com/aholstenson/kvarn/internal/agent/repocontext"
	"github.com/aholstenson/kvarn/internal/attachment"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/limits"
	"github.com/aholstenson/kvarn/internal/observability/reqid"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	"github.com/aholstenson/kvarn/internal/preview"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// endMessage is the final message of a session ended with cause.
func endMessage(cause error) string {
	msg := strings.TrimPrefix(strings.TrimPrefix(cause.Error(), errSessionEnded.Error()), ": ")
	if msg == "" {
		return "Session ended"
	}
	return msg
}

// errSessionEnded is the cause attached to an interactive session stopped by
// EndSession. failRun and the run's own teardown record it as
// session.StateCompleted: the user closed the session, nothing broke.
var errSessionEnded = errors.New("session ended")

// endCause builds the cause recorded on an ended session.
func endCause(reason string) error {
	if reason == "" {
		return errSessionEnded
	}
	return fmt.Errorf("%w: %s", errSessionEnded, reason)
}

// Refs in the host clone of an interactive session. A submit squashes the
// work since the last submit into one commit, made in a copy of the clone and
// fetched back as submittingRef. When the delivery lands, submittedRef moves
// to it, so submittedRef is always the commit the forge has: the parent of
// the next submit's commit.
const (
	submittingRef = "refs/kvarn/submitting"
	submittedRef  = "refs/kvarn/submitted"
	// abandonedRefPrefix names, in the host clone, each branch a submit
	// pushed without a pull request because a later step failed for good.
	// The next submit opens its pull request from another branch, because
	// its commit does not build on the one already on the forge.
	abandonedRefPrefix = "refs/kvarn/abandoned/"
)

// interactiveRun is one live interactive session on this orchestrator: the
// unit that owns everything the session holds while it is live.
//
// The run has two halves. The durable half lives on the host and outlives a
// VM: the host clone with its checkpoint commits, the cost tracker, the turn
// count and the mailbox of commands. The live half is attached to a VM: the
// sandbox, the scheduler lease and the agent conversation. attach installs
// the live half and detach drops it. Suspending a session is detach (after
// the conversation state and a checkpoint are stored), and resuming is attach
// with a sandbox rebuilt from a snapshot or from the checkpoint commit and a
// conversation restored with RestoreInteractive.
//
// One goroutine, loop, does all the work: it runs turns and submits one at a
// time and is the only writer of the session's state. RPC handlers only put
// commands in the mailbox, or call the conversation's Enqueue and Interrupt,
// which are safe from any goroutine.
type interactiveRun struct {
	s    *Service
	id   string
	spec jobSpec
	log  *slog.Logger

	// ctx is the run's root context from beginJob. Cancelling it with
	// errJobCancelled or errSessionEnded closes the session; a plain cancel
	// (shutdown) leaves the session's work on disk for a later process.
	ctx    context.Context
	cancel context.CancelCauseFunc
	// termCtx is ctx without its cancellation, for writes that have to land
	// while the run winds down.
	termCtx context.Context

	// clonePath is the durable host clone, <jobs>/interactive/<session>.
	// Nothing else uses the directory, and only the run, EndSession and a
	// cancel delete it.
	clonePath string

	// Set once by start, before the first command runs; read-only after.
	cfg        *projconfig.Config
	mode       *coding.Mode
	fr         *resolvedForge
	prBehavior forgeconfig.Behavior
	costLimits limits.Interactive
	rc         *repocontext.RepoContext
	branch     string
	baseCommit string

	mu sync.Mutex
	// tracker is the session's cost tracker. It is set once, under mu, when
	// the run is ready; a budget raise can reach the run before that.
	tracker *cost.Tracker
	// pendingMaxUSD is a session total raised before the tracker existed.
	// The tracker takes it when it is made. Zero when there is none.
	pendingMaxUSD float64
	// The live half. All nil while the run is detached from a VM.
	sandbox      Sandbox
	lease        scheduler.Lease
	conv         agent.InteractiveConversation
	checkpointer *runCheckpointer
	// git is the chat's git endpoint, the guest's origin. It is made once,
	// when the clone path is final, and every VM of the run gets its handler.
	git *chatGitRemote

	// started is set once start has attached the first VM. Before it, the run
	// counts as busy, the same as a one-shot job that clones and boots.
	started bool
	busy    runActivity
	// turnActive is set while RunTurn runs, which is when Enqueue and
	// Interrupt reach the agent.
	turnActive bool
	// turnCancel stops the current turn or submit step. The cost tracker uses
	// it, so a spent budget stops the work in progress and not the session.
	turnCancel context.CancelCauseFunc
	turn       int
	// checkpoint is the commit in the clone whose tree is the guest's
	// workspace. For a chat that keeps the guest's commits it is the WIP
	// commit, or head when the workspace is clean.
	checkpoint string
	// head is the guest's HEAD commit as the host last saw it, for a chat
	// that keeps the guest's commits (see syncsGit).
	head string
	// syncMu orders the bundle transfers with the guest repository.
	syncMu sync.Mutex
	// gitNotice opens the next message to the agent: news about the chat's
	// branches that its system prompt does not have yet.
	gitNotice string
	// extractBase is the commit in the clone whose tree the guest's workspace
	// started from: the base commit after the first boot, the checkpoint
	// commit a cold resume booted from after that.
	extractBase string
	// durableStale is set when the newest checkpoint or conversation could
	// not be stored, so the stored pair is older than the live session.
	durableStale bool
	queue        []runCommand
	// note is the message the session shows when it next waits for input.
	note string
	// requests are the user's messages since the last submit, quoted in the
	// comment the next submit posts.
	requests []chatRequest
	worklog  *worklogCollector
	// runToken tells the runs of one session apart, so a delivery knows
	// whether the work log it quoted is this run's.
	runToken string
	// consumed is how far the agent got through the user's messages. It is
	// stored with the conversation, so a restored session runs the messages
	// the agent never had.
	consumed consumedMessages
	// sawFinal records that the agent reported its reply itself during the
	// current turn.
	sawFinal atomic.Bool

	// suspended is set while the session has no VM: the live half is
	// detached and the lease is back with the scheduler.
	suspended bool
	// parked is a VM this process saved to a memory snapshot, kept with its
	// sandbox and conversation so that a resume continues them. Nil when no
	// snapshot of this process exists.
	parked *parkedVM
	// idleSince is when the run last settled to wait for input.
	idleSince time.Time
	// proxyCA is the egress proxy CA the newest VM trusts, and caNotAfter
	// when it expires, or zero when it is not known.
	proxyCA    []byte
	caNotAfter time.Time
	// caCycledFor is the CA expiry a suspend and resume was last asked for,
	// so the same CA is not cycled for twice.
	caCycledFor time.Time
	// suspendPending is set while a suspend that the idle policy, a shutdown
	// or capacity pressure asked for waits in the mailbox, so the policy does
	// not ask twice.
	suspendPending bool
	// previewSites are the addresses of the chat's preview, or nil when the
	// chat serves none. Set once with the config.
	previewSites []projconfig.ResolvedSite
	// previewCancel stops the newest preview bring-up, and previewOp is that
	// bring-up. Both nil when none was started on the current VM.
	previewCancel context.CancelFunc
	previewOp     *previewBringUp
	// previewKept is the serving half of the preview that a suspend took out
	// of routing. A resume from a memory snapshot in this process finds its
	// serve steps still running and routes to it again. Nil otherwise.
	previewKept *previewInstance
	// previewStale are preview shells that no instance uses any more, but
	// that can still be open in the guest: the shell of a kept half that a
	// newer one replaced, and the shells a snapshot of another process
	// names. Each is shell-only (see previewInstance.shellOnly). The next
	// bring-up on their VM, or the end of the preview, closes them.
	previewStale []*previewInstance
	// previewMu orders the start and the stop of bring-ups, so that only one
	// runs at a time. It is held while a stop waits for a bring-up to return,
	// and a bring-up never takes it, so it is never held across a guest
	// command of its own.
	previewMu sync.Mutex

	// held are the commands that need a VM while the session is suspended
	// and the host drains. They wait, in order, until the drain ends. A
	// process that stops first loses them from memory, but a message is in
	// the event log after the newest one the agent had, so the next process
	// runs it.
	held []runCommand

	wake      chan struct{}
	startedAt time.Time
}

// chatRequest is one message of the user, with the sequence of the event that
// recorded it. The job prompt has sequence 0.
type chatRequest struct {
	seq  int64
	text string
}

// deliveredWork is what a landed delivery carried: the requests through a
// sequence and the first entries of a run's work log. The next submit quotes
// only what came after.
type deliveredWork struct {
	requestsThrough int64
	worklogEntries  int
	runToken        string
	// headBranch is the branch of the pull request the delivery opened, or
	// "" when it opened none. The agent must not rewrite it from now on.
	headBranch string
}

// runActivity is what the run's loop is doing.
type runActivity int

const (
	activityIdle runActivity = iota
	activityTurn
	activitySubmit
)

// commandKind is a kind of work for the run's loop.
type commandKind int

const (
	commandMessage commandKind = iota
	commandSubmit
	// commandNote changes the message shown while the session waits, from
	// outside the loop: a delivery that ended after its submit returned.
	commandNote
	// commandSuspend saves the VM and gives back its capacity. It does
	// nothing unless the session waits for input with nothing queued.
	commandSuspend
	// commandResume gets the session a VM again.
	commandResume
)

// runCommand is one entry of the run's mailbox.
type runCommand struct {
	kind commandKind
	// first marks the job prompt, which is built from the prepared run.
	first bool
	// prompt marks the job prompt sent again by a restored session that
	// never ran it. It is prepared like any other message.
	prompt bool
	// seq is the event sequence of the user message, or 0 for a command that
	// is not one.
	seq   int64
	text  string
	files []attachment.File
	// prepared is the message already planned and shipped into the guest, for
	// a message that missed the turn it was meant for.
	prepared *agent.UserMessage
	// delivered is set on a note about a delivery that landed: the work it
	// carried is on the forge, so the next submit's comment leaves it out.
	delivered *deliveredWork
	// reason is why a suspend or a resume was asked for.
	reason string
	// submitID identifies a submit in the SubmitResult events it reports.
	submitID string
	// done, when set, is closed after the loop has handled the command.
	done chan struct{}
}

// interactiveRunFor returns the live run of a session, or nil.
func (s *Service) interactiveRunFor(sessionID string) *interactiveRun {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	if job, ok := s.running[sessionID]; ok {
		return job.run
	}
	return nil
}

// idle reports whether the run waits for the user with nothing to do. An idle
// run keeps its VM and its lease, but not its place in the dispatcher's
// pipeline count: that count bounds work that clones and waits for capacity,
// and a run that waits for a person does neither.
func (r *interactiveRun) idle() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.started && r.busy == activityIdle
}

// runInteractive runs an interactive session from its dispatch until it is
// closed. rootCtx and cancelJob come from beginJob, like runJob's.
func (s *Service) runInteractive(rootCtx context.Context, cancelJob context.CancelCauseFunc, spec jobSpec) {
	r := s.newInteractiveRun(rootCtx, cancelJob, spec)
	r.requests = []chatRequest{{seq: 0, text: spec.userPrompt}}
	// The job prompt is the first turn. It is in the mailbox before the run
	// is registered, so a message sent while the VM boots comes after it.
	r.queue = []runCommand{{kind: commandMessage, first: true}}
	s.registerRun(r)

	defer s.jobsWG.Done()
	defer s.endJob(r.id)
	defer cancelJob(nil)

	if !r.start() {
		return
	}
	r.loop()
	r.teardown()
}

// newInteractiveRun builds the run of a session on the root context that
// beginJob made for it.
func (s *Service) newInteractiveRun(rootCtx context.Context, cancelJob context.CancelCauseFunc, spec jobSpec) *interactiveRun {
	return &interactiveRun{
		s:         s,
		id:        spec.sessionID,
		spec:      spec,
		ctx:       rootCtx,
		cancel:    cancelJob,
		termCtx:   context.WithoutCancel(rootCtx),
		log:       reqid.LoggerFrom(rootCtx).With("session_id", spec.sessionID, "project", spec.proj.Name, "interactive", true),
		worklog:   &worklogCollector{},
		runToken:  newRunToken(),
		wake:      make(chan struct{}, 1),
		startedAt: time.Now(),
		clonePath: s.deliveries.interactiveDir(spec.sessionID),
	}
}

// registerRun puts the run on the session's entry in the in-flight census.
func (s *Service) registerRun(r *interactiveRun) {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	if job, ok := s.running[r.id]; ok {
		job.run = r
		s.running[r.id] = job
	}
}

// start prepares the session the way runJob prepares a job, keeping the clone
// in the session's durable directory, and attaches the first VM. It reports
// false after it has recorded why the session could not start.
func (r *interactiveRun) start() bool {
	s, spec, log := r.s, r.spec, r.log
	modeName := spec.modeName
	if modeName == "" {
		modeName = coding.ModeInteractive.Name
	}
	log = log.With("mode", modeName)
	r.log = log
	jobStart := time.Now()
	fail := func(err error) bool {
		s.failRun(r.termCtx, r.ctx, r.id, err)
		r.removeWork()
		r.recordEnd(jobStart, modeName)
		return false
	}

	ia, ok := s.agent.(agent.InteractiveAgent)
	if !ok {
		return fail(errors.New("the configured agent cannot hold interactive sessions"))
	}

	log.Info("interactive session started", "repo", spec.proj.RepoURL)
	userDefaults := s.loadUserDefaults(r.ctx, log)
	r.costLimits = limits.ResolveInteractive(spec.proj, userDefaults, modeName)
	// The run is registered already, so a raise after this read reaches the
	// run, and a raise before it is in the store.
	s.budgetMu.Lock()
	if sess, err := s.sessionMgr.Get(r.ctx, r.id); err == nil {
		r.applyRaisedBudget(sess)
	}
	s.budgetMu.Unlock()

	if err := os.RemoveAll(r.clonePath); err != nil {
		return fail(fmt.Errorf("prepare the session directory: %w", err))
	}
	if err := os.MkdirAll(r.clonePath, 0o700); err != nil {
		return fail(fmt.Errorf("prepare the session directory: %w", err))
	}
	// The record names the clone before anything is in it, so a process that
	// stops during the clone or the boot leaves a directory EndSession finds.
	if err := r.saveSuspendInfo(); err != nil {
		log.Warn("failed to record where the session's work is", "error", err)
	}

	r.initGitRemote()

	// A chat gets no merge tools: its agent commits and merges with git in
	// the guest itself, and fetches the base branch from the chat's git
	// endpoint.
	prep, err := s.prepareRun(r.ctx, spec, prepareOpts{
		cloneDir:     r.clonePath,
		modeName:     modeName,
		userDefaults: userDefaults,
		noMerge:      true,
		git:          r.git,
	}, log)
	if err != nil {
		return fail(err)
	}

	base, err := gitscm.ResolveRef(r.ctx, r.clonePath, "HEAD")
	if err != nil {
		prep.sandbox.Close()
		prep.lease.Release()
		return fail(fmt.Errorf("read the session's base commit: %w", err))
	}
	r.cfg = prep.cfg
	r.mode = prep.mode
	r.fr = prep.fr
	r.prBehavior = prep.prBehavior
	r.rc = prep.rc
	r.branch = prep.branch
	r.spec.preview = prep.preview.chatPreviewDecision
	r.previewSites = prep.preview.sites
	r.baseCommit = base
	r.checkpoint = base
	r.head = base
	r.extractBase = base
	r.setTracker(r.newTracker(cost.Report{}))
	if err := r.saveSuspendInfo(); err != nil {
		log.Warn("failed to record where the session's work is", "error", err)
	}

	conv, err := ia.StartInteractive(r.ctx, r.agentContext(prep.sandbox, prep.agentPrompt, prep.promptAttachments), agent.InteractiveOptions{})
	if err != nil {
		prep.sandbox.Close()
		prep.lease.Release()
		return fail(fmt.Errorf("agent: %w", err))
	}

	r.attach(prep.sandbox, prep.lease, conv)
	r.mu.Lock()
	r.queue[0].text = prep.agentPrompt
	r.queue[0].files = prep.promptAttachments
	r.started = true
	r.mu.Unlock()
	r.startPreview(prep.sandbox, previewFresh)
	return true
}

// attach installs the live half of the run: a sandbox on a VM, the lease that
// pays for the VM, and a conversation whose runner is that sandbox's.
//
// The guest's workspace started from the tree of r.extractBase, which the
// caller sets before.
func (r *interactiveRun) attach(sb Sandbox, lease scheduler.Lease, conv agent.InteractiveConversation) {
	ca := proxyCAOf(sb)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sandbox = sb
	r.lease = lease
	r.conv = conv
	r.proxyCA = ca
	r.caNotAfter = certNotAfter(ca)
	r.checkpointer = &runCheckpointer{
		sess:        sb,
		cloneDir:    r.clonePath,
		authorName:  r.prBehavior.CommitAuthorName,
		authorEmail: r.prBehavior.CommitAuthorEmail,
		log:         r.log,
		extractBase: r.extractBase,
	}
}

// detach drops the live half of the run: it closes the conversation and the
// VM and gives the lease back. A VM parked in a memory snapshot is closed
// too, without being destroyed again. The host clone, the tracker and the
// mailbox stay. The caller stores the conversation state first if the
// session is to continue.
func (r *interactiveRun) detach() {
	r.mu.Lock()
	conv, sb, lease, parked := r.conv, r.sandbox, r.lease, r.parked
	r.conv, r.sandbox, r.lease, r.checkpointer, r.parked = nil, nil, nil, nil, nil
	r.mu.Unlock()
	if conv != nil {
		_ = conv.Close()
	}
	if sb != nil {
		sb.Close()
	}
	if lease != nil {
		lease.Release()
	}
	parked.close()
}

// agentContext describes the run to the agent.
func (r *interactiveRun) agentContext(sb Sandbox, prompt string, promptFiles []attachment.File) *agent.Context {
	worklog := r.worklog
	progress := r.s.makeProgressHandler(r.ctx, r.id, worklog)
	return &agent.Context{
		ProjectName:       r.spec.proj.Name,
		RepoURL:           r.spec.proj.RepoURL,
		Branch:            r.branch,
		WorkingDir:        sb.GetWorkingDir(),
		SessionID:         sb.GetShellSessionID(),
		Prompt:            prompt,
		Mode:              r.mode,
		Runner:            sb.GetRunner(),
		RepoContext:       r.rc,
		PullRequest:       r.prBehavior.PullRequest,
		Cost:              r.tracker,
		PromptAttachments: promptFiles,
		Preview:           r.agentPreview(),
		ChatGit:           r.chatGit(),
		OnProgress: func(event agent.ProgressEvent) {
			if e, ok := event.(agent.ProgressTextMessage); ok && e.AgentID == "" && e.Final {
				r.sawFinal.Store(true)
			}
			progress(event)
		},
	}
}

// applyRaisedBudget puts a session total a client raised in place of the
// configured one. A raise is for one session and survives restarts, so it
// wins over the configuration that was in force when the run was made.
func (r *interactiveRun) applyRaisedBudget(sess *session.Session) {
	if sess.BudgetMaxUSD > 0 {
		r.costLimits.MaxCostUSD = sess.BudgetMaxUSD
	}
}

// setTracker installs the session's tracker, with a raise that arrived while
// the run was not ready yet.
func (r *interactiveRun) setTracker(t *cost.Tracker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pendingMaxUSD > 0 {
		t.SetMaxUSD(r.pendingMaxUSD)
		r.pendingMaxUSD = 0
	}
	r.tracker = t
}

// costTracker returns the session's tracker, or nil while the run is not
// ready.
func (r *interactiveRun) costTracker() *cost.Tracker {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tracker
}

// currentTurnNumber returns the number of the newest turn.
func (r *interactiveRun) currentTurnNumber() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turn
}

// currentTurn returns the turn in progress, or 0 between turns.
func (r *interactiveRun) currentTurn() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy == activityIdle {
		return 0
	}
	return r.turn
}

// budgetSpentText says that the session total is spent and what the user can
// do about it.
func (r *interactiveRun) budgetSpentText() string {
	limit := r.tracker.Limit().MaxUSD
	ceiling := max(r.costLimits.MaxCostCeilingUSD, limit)
	if ceiling > limit {
		return fmt.Sprintf("the session's budget of $%.2f is spent; raise it with RaiseSessionBudget "+
			"(kvarn chat budget) up to $%.2f, or submit the work that exists", limit, ceiling)
	}
	return fmt.Sprintf("the session's budget of $%.2f is spent and at its ceiling; submit the work that exists or end the session", limit)
}

// newTracker builds the session's cost tracker. prior is what the session
// spent before, in an earlier process; the budget applies to the sum.
//
// The tracker has two caps. The session total stops the turn in progress and
// every later turn until a client raises it. The turn cap stops only the turn
// that reached it. Both report a BudgetEvent before the turn ends.
func (r *interactiveRun) newTracker(prior cost.Report) *cost.Tracker {
	s := r.s
	ceiling := r.costLimits.MaxCostCeilingUSD
	return cost.NewTracker(cost.TrackerOpts{
		Pricing:    s.pricingManager,
		Limit:      cost.Limit{MaxUSD: r.costLimits.MaxCostUSD, WarnFraction: r.costLimits.WarnThreshold},
		Prior:      prior,
		TurnMaxUSD: r.costLimits.MaxTurnCostUSD,
		// A spent budget stops the work in progress. The session survives, so
		// the user can still raise the budget, submit, or end the session.
		Cancel: func(cause error) {
			r.mu.Lock()
			cancel := r.turnCancel
			r.mu.Unlock()
			if cancel != nil {
				cancel(cause)
			}
		},
		OnWarning: func(report cost.Report) {
			limit := r.costTracker().Limit()
			r.log.Info("cost warning threshold crossed", "usd", report.TotalUSD, "limit_usd", limit.MaxUSD)
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.CostEvent{
				SessionID: r.id, Kind: session.CostUpdateWarning, Report: report, Limit: limit,
			})
			s.sessionMgr.UpdateCost(r.termCtx, r.id, report)
		},
		OnOverBudget: func(report cost.Report) {
			limit := r.costTracker().Limit()
			r.log.Warn("session budget reached; stopping the current turn", "usd", report.TotalUSD, "limit_usd", limit.MaxUSD)
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.CostEvent{
				SessionID: r.id, Kind: session.CostUpdateOverBudget, Report: report, Limit: limit,
			})
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.BudgetEvent{
				SessionID: r.id, Kind: session.BudgetReached, SpentUSD: report.TotalUSD,
				LimitUSD: limit.MaxUSD, CeilingUSD: max(ceiling, limit.MaxUSD), Turn: r.currentTurn(),
			})
			s.sessionMgr.UpdateCost(r.termCtx, r.id, report)
		},
		OnTurnOverBudget: func(report cost.TurnReport) {
			limit := r.costTracker().Limit()
			r.log.Warn("turn reached its cap; stopping it", "turn_usd", report.TurnUSD, "turn_limit_usd", report.TurnMaxUSD)
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.BudgetEvent{
				SessionID: r.id, Kind: session.BudgetTurnCapReached, SpentUSD: report.Total.TotalUSD,
				LimitUSD: limit.MaxUSD, CeilingUSD: max(ceiling, limit.MaxUSD),
				TurnSpentUSD: report.TurnUSD, TurnLimitUSD: report.TurnMaxUSD, Turn: r.currentTurn(),
			})
			s.sessionMgr.UpdateCost(r.termCtx, r.id, report.Total)
		},
	})
}

// errRunClosing is what push returns once the run's context has ended: the
// loop takes no more commands, so the command would be lost.
var errRunClosing = errors.New("the session is closing")

// push adds a command to the mailbox and wakes the loop. It fails when the
// run is closing.
func (r *interactiveRun) push(cmd runCommand) error {
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return errRunClosing
	}
	r.queue = append(r.queue, cmd)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return nil
}

// closing reports whether the run's context has ended.
func (r *interactiveRun) closing() bool {
	return r.ctx.Err() != nil
}

// next takes the next command, waiting for one. It returns false when the
// run's context ends.
func (r *interactiveRun) next() (runCommand, bool) {
	for {
		r.mu.Lock()
		if len(r.queue) > 0 && r.ctx.Err() == nil {
			cmd := r.queue[0]
			r.queue = r.queue[1:]
			if cmd.kind == commandSubmit {
				r.busy = activitySubmit
			} else if cmd.kind == commandMessage {
				r.busy = activityTurn
			}
			r.mu.Unlock()
			return cmd, true
		}
		r.mu.Unlock()
		select {
		case <-r.ctx.Done():
			return runCommand{}, false
		case <-r.wake:
		}
	}
}

// loop runs commands until the run's context ends.
func (r *interactiveRun) loop() {
	for {
		cmd, ok := r.next()
		if !ok {
			return
		}
		if r.holdForDrain(cmd) {
			if cmd.done != nil {
				close(cmd.done)
			}
			r.settle()
			continue
		}
		switch cmd.kind {
		case commandMessage:
			// A message to a suspended session resumes it first.
			if err := r.ensureLive(resumeReasonMessage); err != nil {
				if r.ctx.Err() == nil {
					r.consume(cmd)
				}
				r.failTurn("the session could not resume: " + err.Error())
			} else {
				r.runTurn(cmd)
			}
		case commandSubmit:
			if err := r.ensureLive(resumeReasonSubmit); err != nil {
				r.endSubmit(cmd.submitID, session.SubmitFailed, "Submit failed: the session could not resume: "+err.Error())
			} else {
				r.submit(cmd.submitID)
			}
		case commandSuspend:
			r.suspend(cmd.reason)
		case commandResume:
			_ = r.ensureLive(cmd.reason)
		case commandNote:
			r.mu.Lock()
			r.note = cmd.text
			if cmd.delivered != nil {
				r.forgetDelivered(cmd.delivered)
			}
			if cmd.delivered != nil && cmd.delivered.headBranch != "" && r.syncsGit() {
				r.gitNotice = headBranchNotice(cmd.delivered.headBranch)
			}
			r.mu.Unlock()
		}
		if cmd.done != nil {
			close(cmd.done)
		}
		if r.ctx.Err() != nil {
			return
		}
		r.settle()
	}
}

// forgetDelivered drops the requests and work log entries a landed delivery
// carried. Whatever came after it stays for the next submit. The work log is
// only this run's: a run restored after a restart starts with an empty one.
// The caller holds r.mu.
func (r *interactiveRun) forgetDelivered(d *deliveredWork) {
	kept := r.requests[:0]
	for _, req := range r.requests {
		if req.seq > d.requestsThrough {
			kept = append(kept, req)
		}
	}
	r.requests = kept
	if d.runToken == r.runToken {
		r.worklog.dropFirst(d.worklogEntries)
	}
}

// consume records that the agent has had the message of cmd, or that the
// session answered it without a turn. Either way a restored session does not
// run it again.
func (r *interactiveRun) consume(cmd runCommand) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.consumeLocked(cmd.first || cmd.prompt, cmd.seq)
}

// consumeLocked is consume for a caller that holds r.mu.
func (r *interactiveRun) consumeLocked(prompt bool, seq int64) {
	if prompt {
		r.consumed.Prompt = true
	}
	r.consumed.MessagesThrough = max(r.consumed.MessagesThrough, seq)
}

// holdForDrain keeps a command that needs a VM from resuming the session
// while the host drains: a drain comes before a restart, and a VM started now
// would be suspended again or lost. A message or a submit waits for the drain
// to end; a resume is dropped, since the next message resumes the session
// anyway. A command also waits when an earlier one waits, so the order stays.
func (r *interactiveRun) holdForDrain(cmd runCommand) bool {
	switch cmd.kind {
	case commandMessage, commandSubmit, commandResume:
	default:
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.suspended || (len(r.held) == 0 && !r.s.isDraining()) {
		return false
	}
	if cmd.kind != commandResume {
		r.held = append(r.held, cmd)
		r.note = "Message recorded; the host is draining, so the session resumes when the drain ends or after a restart"
	}
	return true
}

// releaseHeld puts the commands held during a drain back at the front of the
// mailbox, in their order.
func (r *interactiveRun) releaseHeld() {
	r.mu.Lock()
	if len(r.held) == 0 {
		r.mu.Unlock()
		return
	}
	r.queue = append(r.held, r.queue...)
	r.held = nil
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// withNotice puts notice in front of the text of msg.
func withNotice(notice string, msg *agent.UserMessage) *agent.UserMessage {
	out := *msg
	if out.Text == "" {
		out.Text = notice
	} else {
		out.Text = notice + "\n\n" + out.Text
	}
	return &out
}

// setNote sets the message the session shows when it next waits.
func (r *interactiveRun) setNote(note string) {
	r.mu.Lock()
	r.note = note
	r.mu.Unlock()
}

// failTurn records a turn that could not start at all.
func (r *interactiveRun) failTurn(errText string) {
	r.mu.Lock()
	r.turn++
	turn := r.turn
	r.note = "Turn failed: " + errText
	r.mu.Unlock()
	r.s.sessionMgr.EmitEvent(r.termCtx, r.id, session.TurnEvent{SessionID: r.id, Phase: session.TurnStarted, Turn: turn})
	r.s.sessionMgr.EmitEvent(r.termCtx, r.id, session.TurnEvent{
		SessionID: r.id, Phase: session.TurnEnded, Turn: turn, Outcome: session.TurnOutcomeFailed, Error: errText,
	})
}

// refuseOverBudget answers a message that arrives after the session total
// is spent. No turn starts; the session reports the budget again, so a
// client that missed the first report learns how to raise it.
func (r *interactiveRun) refuseOverBudget() {
	report := r.tracker.Snapshot()
	limit := r.tracker.Limit().MaxUSD
	r.s.sessionMgr.EmitEvent(r.termCtx, r.id, session.BudgetEvent{
		SessionID: r.id, Kind: session.BudgetReached, SpentUSD: report.TotalUSD,
		LimitUSD: limit, CeilingUSD: max(r.costLimits.MaxCostCeilingUSD, limit),
	})
	r.setNote("Message not run: " + r.budgetSpentText() + "; then send the message again")
}

// settle moves the session to awaiting_input once the mailbox is empty. The
// state is written from the loop only, so it cannot race the next turn.
//
// A suspended session stays suspended: it only shows a note when one is set.
// A state that is already shown is not written again, so a command that
// changed nothing adds no event.
func (r *interactiveRun) settle() {
	r.mu.Lock()
	if len(r.queue) > 0 {
		r.mu.Unlock()
		return
	}
	wasBusy := r.busy != activityIdle
	r.busy = activityIdle
	note := r.note
	state := session.StateAwaitingInput
	if r.suspended {
		state = session.StateSuspended
		r.note = ""
	} else {
		r.idleSince = time.Now()
		if note == "" {
			note = "Waiting for input"
		}
	}
	r.mu.Unlock()
	if note != "" {
		current, err := r.s.sessionMgr.Get(r.termCtx, r.id)
		if err != nil || current.State != state || current.Message != note {
			r.s.sessionMgr.UpdateState(r.termCtx, r.id, state, note)
		}
	}
	if wasBusy {
		// The run no longer counts against the pipeline, so a backlog entry
		// may fit now.
		r.s.dispatcher.poke()
	}
}

// beginStep makes a context for one turn or submit step that the cost
// tracker can stop.
func (r *interactiveRun) beginStep() (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(r.ctx)
	r.mu.Lock()
	r.turnCancel = cancel
	r.mu.Unlock()
	return ctx, func() {
		r.mu.Lock()
		r.turnCancel = nil
		r.mu.Unlock()
		cancel(nil)
	}
}

// runTurn runs one turn and reports how it ended. It never ends the session:
// a turn that fails is reported, and the session waits for the next message.
//
// A message that arrives after the session total is spent starts no turn. The
// session reports the budget again and says how to raise it.
func (r *interactiveRun) runTurn(cmd runCommand) agent.TurnOutcome {
	s, log := r.s, r.log
	if r.tracker.OverBudget() {
		r.consume(cmd)
		r.refuseOverBudget()
		return ""
	}

	r.mu.Lock()
	r.turn++
	turn := r.turn
	conv, sb := r.conv, r.sandbox
	r.mu.Unlock()

	s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateRunning, fmt.Sprintf("Turn %d", turn))
	s.sessionMgr.EmitEvent(r.termCtx, r.id, session.TurnEvent{SessionID: r.id, Phase: session.TurnStarted, Turn: turn})

	end := func(outcome session.TurnOutcome, errText, note string) {
		s.sessionMgr.EmitEvent(r.termCtx, r.id, session.TurnEvent{
			SessionID: r.id, Phase: session.TurnEnded, Turn: turn, Outcome: outcome, Error: errText,
		})
		r.mu.Lock()
		r.note = note
		r.mu.Unlock()
	}

	if conv == nil || sb == nil {
		r.consume(cmd)
		end(session.TurnOutcomeFailed, "the session has no VM", "Turn failed: the session has no VM")
		return ""
	}

	msg := cmd.prepared
	if msg == nil {
		if cmd.first {
			msg = &agent.UserMessage{Text: cmd.text, Attachments: cmd.files}
		} else {
			prepared, err := r.prepareMessage(r.ctx, conv, sb, cmd.text, cmd.files)
			if err != nil {
				// A message the closing of the session cut short is left
				// for the session to run once it is restored.
				if r.ctx.Err() == nil {
					r.consume(cmd)
				}
				log.Error("could not prepare the message", "error", err)
				end(session.TurnOutcomeFailed, err.Error(), "Turn failed: "+err.Error())
				return ""
			}
			msg = prepared
		}
	}

	ctx, done := r.beginStep()
	r.sawFinal.Store(false)
	r.mu.Lock()
	r.turnActive = true
	r.consumeLocked(cmd.first || cmd.prompt, cmd.seq)
	if r.gitNotice != "" {
		msg = withNotice(r.gitNotice, msg)
		r.gitNotice = ""
	}
	r.mu.Unlock()
	r.tracker.BeginTurn()
	res, err := conv.RunTurn(ctx, *msg)
	r.tracker.EndTurn()
	r.mu.Lock()
	r.turnActive = false
	r.mu.Unlock()
	cause := context.Cause(ctx)
	done()
	s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())

	if r.ctx.Err() != nil {
		// The session is closing; teardown records how it ended.
		end(session.TurnOutcomeInterrupted, "the session was closed", "")
		return agent.OutcomeInterrupted
	}

	// A budget stop is reported as such even when the agent returned
	// without an error: the turn did not end on its own.
	switch {
	case errors.Is(cause, cost.ErrBudgetExceeded):
		log.Warn("turn stopped: the session budget is spent", "turn", turn)
		r.afterTurn(turn)
		text := r.budgetSpentText()
		end(session.TurnOutcomeBudget, text, "Turn stopped: "+text)
		return ""
	case errors.Is(cause, cost.ErrTurnBudgetExceeded):
		log.Warn("turn stopped at its cap", "turn", turn)
		r.afterTurn(turn)
		text := fmt.Sprintf("the turn reached its cap of $%.2f", r.costLimits.MaxTurnCostUSD)
		end(session.TurnOutcomeBudget, text, "Turn stopped: "+text+"; send a message to continue")
		return ""
	}

	if err != nil {
		errText := err.Error()
		log.Error("turn failed", "turn", turn, "error", err)
		r.afterTurn(turn)
		end(session.TurnOutcomeFailed, errText, "Turn failed: "+errText)
		return ""
	}

	if res.Outcome == agent.OutcomeInputRequested && res.Question != nil {
		s.sessionMgr.EmitEvent(r.termCtx, r.id, session.InputRequestedEvent{
			SessionID: r.id, Turn: turn, Question: res.Question.Text, Choices: res.Question.Choices,
		})
	}
	// A client shows the parent's final message as the reply. An agent that
	// did not mark one gets its last text reported that way here.
	if !r.sawFinal.Load() && strings.TrimSpace(res.Text) != "" {
		s.sessionMgr.EmitEvent(r.termCtx, r.id, session.AgentMessageEvent{SessionID: r.id, Text: res.Text, Final: true})
	}

	r.afterTurn(turn)

	switch res.Outcome {
	case agent.OutcomeInputRequested:
		end(session.TurnOutcomeInputRequested, "", "Waiting for an answer")
	case agent.OutcomeInterrupted:
		end(session.TurnOutcomeInterrupted, "interrupted", "Turn interrupted; waiting for input")
	case agent.OutcomeStepLimit:
		end(session.TurnOutcomeInterrupted, "the turn used its whole step budget", "Turn stopped at its step limit; waiting for input")
	default:
		end(session.TurnOutcomeReply, "", "Waiting for input")
	}
	return res.Outcome
}

// afterTurn makes the end of a turn durable and reports the checkpoint. A
// failure here is logged and the session goes on; the previous checkpoint
// and the conversation that matches it are still stored.
func (r *interactiveRun) afterTurn(turn int) {
	sha, err := r.persist(r.termCtx, fmt.Sprintf("kvarn: checkpoint after turn %d", turn))
	if err != nil {
		return
	}
	r.emitCheckpoint(turn, sha)
}

// emitCheckpoint reports a checkpoint commit and how many files it changes
// from the base commit.
func (r *interactiveRun) emitCheckpoint(turn int, sha string) {
	changed := 0
	if paths, err := gitscm.ChangedPaths(r.termCtx, r.clonePath, r.baseCommit, sha); err == nil {
		changed = len(paths)
	}
	r.s.sessionMgr.EmitEvent(r.termCtx, r.id, session.CheckpointEvent{
		SessionID: r.id, Turn: turn, Commit: sha, ChangedFiles: changed,
	})
}

// persist stores the session's work as a pair that a resume can trust: the
// workspace as a checkpoint commit in the host clone, then the conversation
// together with the name of that commit. For a chat that keeps the guest's
// commits, the checkpoint is a sync (syncWorkspace), and the conversation
// also names the guest's head. A resume restores the conversation
// and boots from the commit it names, so the agent never sees a workspace
// that differs from what it remembers, even when this process stops between
// the two writes. When the checkpoint fails, the conversation is not stored
// either: the stored pair stays the previous one. The commits of the stored
// pair keep a ref (storedHeadRef, storedWIPRef) until the next pair is
// stored, so no git gc can delete them between the two writes. It returns the
// checkpoint commit, or why one of the two writes did not land.
func (r *interactiveRun) persist(ctx context.Context, message string) (string, error) {
	s, log := r.s, r.log
	r.mu.Lock()
	cp, conv, sb := r.checkpointer, r.conv, r.sandbox
	r.mu.Unlock()
	if cp == nil || conv == nil || sb == nil {
		return "", errors.New("the session has no VM")
	}
	fail := func(err error) (string, error) {
		r.mu.Lock()
		r.durableStale = true
		r.mu.Unlock()
		return "", err
	}

	var sha, head string
	if r.syncsGit() {
		snap, err := r.syncWorkspace(ctx, sb)
		if err != nil {
			log.Error("failed to take the guest's work to the host", "error", err)
			return fail(err)
		}
		head, sha = snap.Head, snap.WIP
		if sha == "" {
			sha = head
		}
	} else {
		var err error
		if sha, _, err = cp.checkpointTurn(ctx, message); err != nil {
			log.Error("failed to checkpoint the session's work", "error", err)
			return fail(err)
		}
	}
	// The marker is read before the state, so a message that reaches the
	// agent in between is run again after a restore rather than lost.
	r.mu.Lock()
	consumed := r.consumed
	r.mu.Unlock()
	state, err := conv.ExportState()
	if err == nil {
		state, err = encodeConversation(sha, head, state, consumed)
	}
	if err == nil {
		err = s.sessionMgr.PutTranscript(ctx, r.id, state)
	}
	if err != nil {
		log.Error("failed to store the conversation", "error", err)
		return fail(fmt.Errorf("store the conversation: %w", err))
	}
	if head != "" {
		// The new pair is stored, so the refs that keep its commits move to
		// it. A failure only leaves them at the pair before: chatHeadRef and
		// chatWIPRef keep the new commits.
		wip := ""
		if sha != head {
			wip = sha
		}
		if err := setStoredRefs(ctx, r.clonePath, head, wip); err != nil {
			log.Warn("failed to record the stored head", "error", err)
		}
	}

	r.mu.Lock()
	r.checkpoint = sha
	if head != "" {
		r.head = head
	}
	r.durableStale = false
	r.mu.Unlock()
	// The stored conversation already names the commit, so a record that
	// lags behind still resumes consistently.
	if err := r.saveSuspendInfo(); err != nil {
		log.Warn("failed to record the checkpoint", "error", err)
	}
	return sha, nil
}

// saveSuspendInfo records where the session's work is on the host, keeping a
// snapshot directory an earlier suspend recorded.
func (r *interactiveRun) saveSuspendInfo() error {
	info := &session.SuspendInfo{SessionID: r.id}
	if prev, err := r.s.sessionMgr.GetSuspendInfo(r.termCtx, r.id); err == nil {
		info = prev
	}
	r.mu.Lock()
	info.ClonePath = r.clonePath
	info.BaseCommit = r.baseCommit
	if r.checkpoint != r.baseCommit {
		info.CheckpointCommit = r.checkpoint
	}
	info.HeadCommit = r.head
	r.mu.Unlock()
	return r.s.sessionMgr.SaveSuspendInfo(r.termCtx, info)
}

// prepareMessage turns a user's message into what the agent receives: the
// files the model takes go into the message, the ones meant for the VM are
// written there, and the text lists them all.
func (r *interactiveRun) prepareMessage(ctx context.Context, conv agent.InteractiveConversation, sb Sandbox, text string, files []attachment.File) (*agent.UserMessage, error) {
	if len(files) == 0 {
		return &agent.UserMessage{Text: text}, nil
	}
	var candidates, inVM []attachment.File
	for _, f := range files {
		if f.PromptCandidate() {
			candidates = append(candidates, f)
		}
		if f.Delivery.InVM() {
			inVM = append(inVM, f)
		}
	}
	var inPrompt []attachment.File
	if len(candidates) > 0 {
		planned, err := conv.PlanPromptAttachments(ctx, candidates)
		if err != nil {
			return nil, fmt.Errorf("attachments cannot go into the message: %w", err)
		}
		inPrompt = planned
	}
	if len(inVM) > 0 {
		if err := sandbox.WriteAttachments(ctx, sb.GetRunner(), inVM); err != nil {
			return nil, err
		}
	}
	stored := make([]session.Attachment, len(files))
	for i, f := range files {
		stored[i] = session.Attachment{Name: f.Name, MediaType: f.MediaType, Size: int64(len(f.Data)), Delivery: f.Delivery}
	}
	rendered := coding.ModeInteractive.BuildPrompt(coding.ContextInput{
		Task:        text,
		Attachments: attachmentRefs(stored, inPrompt),
	})
	return &agent.UserMessage{Text: rendered, Attachments: inPrompt}, nil
}

// sendMessage routes a recorded user message to the run. It reports true when
// the message did not start a turn at once: it went into the running turn,
// or it waits for the suspended session to resume. Otherwise the message
// waits in the mailbox and starts a turn of its own. It fails when the run is
// closing and the message cannot be handled.
func (r *interactiveRun) sendMessage(ctx context.Context, seq int64, text string, files []attachment.File) (bool, error) {
	r.mu.Lock()
	r.requests = append(r.requests, chatRequest{seq: seq, text: text})
	conv, sb, active, suspended := r.conv, r.sandbox, r.turnActive, r.suspended
	r.mu.Unlock()

	cmd := runCommand{kind: commandMessage, seq: seq, text: text, files: files}
	if active && conv != nil && sb != nil {
		msg, err := r.prepareMessage(ctx, conv, sb, text, files)
		if err == nil {
			if conv.Enqueue(*msg) {
				// A message the turn took is part of the conversation once
				// the turn ends, even when the turn ends early.
				r.consume(cmd)
				return true, nil
			}
			cmd.prepared = msg
		} else {
			r.log.Warn("could not prepare the message for the running turn; it starts the next one", "error", err)
		}
	}
	r.mu.Lock()
	reserved := false
	if r.started && r.busy == activityIdle {
		// Reserved now, so a submit that arrives before the loop wakes sees a
		// busy session.
		r.busy = activityTurn
		reserved = true
	}
	r.mu.Unlock()
	if err := r.push(cmd); err != nil {
		if reserved {
			r.mu.Lock()
			r.busy = activityIdle
			r.mu.Unlock()
		}
		return false, err
	}
	return suspended, nil
}

// hasWork reports whether a message or a submit waits in the mailbox. The
// caller holds r.mu.
func (r *interactiveRun) hasWork() bool {
	for _, cmd := range r.queue {
		if cmd.kind == commandMessage || cmd.kind == commandSubmit {
			return true
		}
	}
	return false
}

// interrupt stops the running turn. It reports false when no turn runs.
func (r *interactiveRun) interrupt() bool {
	r.mu.Lock()
	conv, active := r.conv, r.turnActive
	r.mu.Unlock()
	if !active || conv == nil {
		return false
	}
	return conv.Interrupt()
}

// requestSubmit puts a submit in the mailbox when the session waits for input
// with nothing else to do, and returns the ID its SubmitResult events carry.
// It returns why it refused otherwise.
func (r *interactiveRun) requestSubmit() (string, error) {
	if r.s.deliveries.owns(r.id) {
		return "", errors.New("the previous submit is still being delivered; wait for it to finish")
	}
	r.mu.Lock()
	switch {
	case !r.started:
		r.mu.Unlock()
		return "", errors.New("the session is still starting; submit once it waits for input")
	case r.busy == activitySubmit:
		r.mu.Unlock()
		return "", errors.New("a submit is running already")
	case r.busy != activityIdle || r.hasWork():
		r.mu.Unlock()
		return "", errors.New("a turn is running; interrupt it or wait for it to end")
	}
	r.busy = activitySubmit
	r.mu.Unlock()
	id := newSubmitID()
	if err := r.push(runCommand{kind: commandSubmit, submitID: id}); err != nil {
		r.mu.Lock()
		r.busy = activityIdle
		r.mu.Unlock()
		return "", err
	}
	return id, nil
}

// teardown ends the run after its context was cancelled. A close by the user
// (EndSession, CancelJob) removes the session's work from the host and records
// the final state. Any other cancel is this process shutting down: the work
// stays on disk and the session stays as it is, for startup reconciliation to
// suspend.
func (r *interactiveRun) teardown() {
	s := r.s
	cause := context.Cause(r.ctx)
	r.interruptWaitingSubmits()
	if !errors.Is(cause, errSessionEnded) && !errors.Is(cause, errJobCancelled) {
		// The orchestrator is stopping with the session live, perhaps in the
		// middle of a turn. The work so far becomes the checkpoint a later
		// resume boots from.
		ctx, cancel := context.WithTimeout(r.termCtx, finalCheckpointTimeout)
		if _, err := r.persist(ctx, "kvarn: checkpoint at shutdown"); err == nil {
			r.log.Info("stored a final checkpoint before the VM stops")
		}
		cancel()
	}
	// The serve steps stop while the VM still runs. A chat that only stops
	// with this process keeps its preview record, so its hostnames still
	// show the holding page.
	if errors.Is(cause, errSessionEnded) || errors.Is(cause, errJobCancelled) {
		r.endPreview()
	} else {
		r.detachPreview()
	}
	r.detach()

	modeName := ""
	if r.mode != nil {
		modeName = r.mode.Name
	}
	switch {
	case errors.Is(cause, errSessionEnded):
		r.removeWork()
		msg := endMessage(cause)
		s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
		s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateCompleted, msg)
		r.log.Info("interactive session ended")
	case errors.Is(cause, errJobCancelled):
		r.removeWork()
		s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
		s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateCancelled, cause.Error())
		r.log.Info("interactive session cancelled")
	default:
		s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
		r.log.Info("interactive session stopped with the orchestrator; its work stays on disk")
	}
	s.instruments.RecordJobEnd(r.termCtx, r.spec.proj.Name, coding.MetricsModeLabel(modeName), interactiveOutcome(cause), time.Since(r.startedAt).Seconds())
}

// recordEnd records the end of a session that never started.
func (r *interactiveRun) recordEnd(start time.Time, modeName string) {
	outcome := "failed"
	if final, err := r.s.sessionMgr.Get(r.termCtx, r.id); err == nil && final.State == session.StateCancelled {
		outcome = "cancelled"
	}
	r.s.instruments.RecordJobEnd(r.termCtx, r.spec.proj.Name, coding.MetricsModeLabel(modeName), outcome, time.Since(start).Seconds())
}

func interactiveOutcome(cause error) string {
	switch {
	case errors.Is(cause, errSessionEnded):
		return "success"
	case errors.Is(cause, errJobCancelled):
		return "cancelled"
	default:
		return "stopped"
	}
}

// removeWork deletes what the session keeps on the host.
func (r *interactiveRun) removeWork() {
	r.s.removeInteractiveWork(r.termCtx, r.id, r.clonePath)
}

// removeInteractiveWork deletes the host clone, any VM snapshot and the
// record that names them. clonePath may be empty; the record is read for
// what it names.
func (s *Service) removeInteractiveWork(ctx context.Context, sessionID, clonePath string) {
	if info, err := s.sessionMgr.GetSuspendInfo(ctx, sessionID); err == nil {
		if info.SnapshotDir != "" {
			_ = os.RemoveAll(info.SnapshotDir)
		}
		if info.ClonePath != "" && info.ClonePath != clonePath {
			_ = os.RemoveAll(info.ClonePath)
		}
	}
	if clonePath != "" {
		_ = os.RemoveAll(clonePath)
	}
	// The chat's preview record goes with its work, which frees its
	// hostnames. A live run has stopped the serve steps already.
	s.previews.removeSession(ctx, preview.SessionPreviewID(sessionID))
	// The clone always lives here, so it goes even when the record that names
	// it was never written.
	_ = os.RemoveAll(s.deliveries.interactiveDir(sessionID))
	_ = os.RemoveAll(s.snapshotDir(sessionID))
	if err := s.sessionMgr.DeleteSuspendInfo(ctx, sessionID); err != nil {
		slog.Warn("could not remove the session's suspend record", "session_id", sessionID, "error", err)
	}
}

// interactiveDir is the durable directory of an interactive session's host
// clone. It is under the jobs directory, so it survives a restart, but
// outside work/ and pending/, so the delivery worker's sweep leaves it alone.
func (w *deliveryWorker) interactiveDir(sessionID string) string {
	return filepath.Join(w.dir, "interactive", sessionID)
}

// newRunToken returns a random token for one run.
func newRunToken() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// gzipBytes compresses the conversation state, which is mostly JSON text.
func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
