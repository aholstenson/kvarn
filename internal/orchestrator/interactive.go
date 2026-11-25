package orchestrator

import (
	"bytes"
	"compress/gzip"
	"context"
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
	costLimits limits.Limits
	rc         *repocontext.RepoContext
	branch     string
	baseCommit string
	tracker    *cost.Tracker

	mu sync.Mutex
	// The live half. All nil while the run is detached from a VM.
	sandbox      Sandbox
	lease        scheduler.Lease
	conv         agent.InteractiveConversation
	checkpointer *runCheckpointer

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
	checkpoint string
	queue      []runCommand
	// note is the message the session shows when it next waits for input.
	note string
	// requests are the user's messages since the last submit, quoted in the
	// comment the next submit posts.
	requests []string
	worklog  *worklogCollector
	// sawFinal records that the agent reported its reply itself during the
	// current turn.
	sawFinal atomic.Bool

	wake      chan struct{}
	startedAt time.Time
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
)

// runCommand is one entry of the run's mailbox.
type runCommand struct {
	kind commandKind
	// first marks the job prompt, which is built from the prepared run.
	first bool
	text  string
	files []attachment.File
	// prepared is the message already planned and shipped into the guest, for
	// a message that missed the turn it was meant for.
	prepared *agent.UserMessage
	// delivered marks a note about a delivery that landed: the work it
	// carried is on the forge, so the next submit's comment starts afresh.
	delivered bool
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
	r := &interactiveRun{
		s:         s,
		id:        spec.sessionID,
		spec:      spec,
		ctx:       rootCtx,
		cancel:    cancelJob,
		termCtx:   context.WithoutCancel(rootCtx),
		log:       reqid.LoggerFrom(rootCtx).With("session_id", spec.sessionID, "project", spec.proj.Name, "interactive", true),
		worklog:   &worklogCollector{},
		wake:      make(chan struct{}, 1),
		requests:  []string{spec.userPrompt},
		startedAt: time.Now(),
	}
	r.clonePath = s.deliveries.interactiveDir(r.id)
	// The job prompt is the first turn. It is in the mailbox before the run
	// is registered, so a message sent while the VM boots comes after it.
	r.queue = []runCommand{{kind: commandMessage, first: true}}

	s.runningMu.Lock()
	if job, ok := s.running[r.id]; ok {
		job.run = r
		s.running[r.id] = job
	}
	s.runningMu.Unlock()

	defer s.jobsWG.Done()
	defer s.endJob(r.id)
	defer cancelJob(nil)

	if !r.start() {
		return
	}
	r.loop()
	r.teardown()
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
	r.costLimits = limits.Resolve(spec.proj, userDefaults, modeName)

	if err := os.RemoveAll(r.clonePath); err != nil {
		return fail(fmt.Errorf("prepare the session directory: %w", err))
	}
	if err := os.MkdirAll(r.clonePath, 0o700); err != nil {
		return fail(fmt.Errorf("prepare the session directory: %w", err))
	}

	// The merge tools need a checkpointer that records the merge in the
	// clone mid-turn and a delivery that pushes it as a merge commit. A submit
	// squashes the turns into one commit instead, so a session gets no merge
	// tools.
	prep, err := s.prepareRun(r.ctx, spec, prepareOpts{
		cloneDir:     r.clonePath,
		modeName:     modeName,
		userDefaults: userDefaults,
		noMerge:      true,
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
	r.baseCommit = base
	r.checkpoint = base
	r.tracker = r.newTracker(cost.Report{})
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
	return true
}

// attach installs the live half of the run: a sandbox on a VM, the lease that
// pays for the VM, and a conversation whose runner is that sandbox's.
func (r *interactiveRun) attach(sb Sandbox, lease scheduler.Lease, conv agent.InteractiveConversation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sandbox = sb
	r.lease = lease
	r.conv = conv
	r.checkpointer = &runCheckpointer{
		sess:        sb,
		cloneDir:    r.clonePath,
		authorName:  r.prBehavior.CommitAuthorName,
		authorEmail: r.prBehavior.CommitAuthorEmail,
		log:         r.log,
		// The guest started from the clone's starting commit.
		extractBase: r.baseCommit,
	}
}

// detach drops the live half of the run: it closes the conversation and the
// VM and gives the lease back. The host clone, the tracker and the mailbox
// stay. The caller stores the conversation state first if the session is to
// continue.
func (r *interactiveRun) detach() {
	r.mu.Lock()
	conv, sb, lease := r.conv, r.sandbox, r.lease
	r.conv, r.sandbox, r.lease, r.checkpointer = nil, nil, nil, nil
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
		OnProgress: func(event agent.ProgressEvent) {
			if e, ok := event.(agent.ProgressTextMessage); ok && e.AgentID == "" && e.Final {
				r.sawFinal.Store(true)
			}
			progress(event)
		},
	}
}

// newTracker builds the session's cost tracker. prior is what the session
// spent before, in an earlier process; the budget applies to the sum.
func (r *interactiveRun) newTracker(prior cost.Report) *cost.Tracker {
	s := r.s
	limit := cost.Limit{MaxUSD: r.costLimits.MaxCostUSD, WarnFraction: r.costLimits.WarnThreshold}
	return cost.NewTracker(cost.TrackerOpts{
		Pricing: s.pricingManager,
		Limit:   limit,
		Prior:   prior,
		// A spent budget stops the work in progress. The session survives, so
		// the user can still end it or submit what is there.
		Cancel: func(cause error) {
			r.mu.Lock()
			cancel := r.turnCancel
			r.mu.Unlock()
			if cancel != nil {
				cancel(cause)
			}
		},
		OnWarning: func(report cost.Report) {
			r.log.Info("cost warning threshold crossed", "usd", report.TotalUSD, "limit_usd", limit.MaxUSD)
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.CostEvent{
				SessionID: r.id, Kind: session.CostUpdateWarning, Report: report, Limit: limit,
			})
			s.sessionMgr.UpdateCost(r.termCtx, r.id, report)
		},
		OnOverBudget: func(report cost.Report) {
			r.log.Warn("cost limit exceeded; stopping the current turn", "usd", report.TotalUSD, "limit_usd", limit.MaxUSD)
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.CostEvent{
				SessionID: r.id, Kind: session.CostUpdateOverBudget, Report: report, Limit: limit,
			})
			s.sessionMgr.UpdateCost(r.termCtx, r.id, report)
		},
	})
}

// push adds a command to the mailbox and wakes the loop.
func (r *interactiveRun) push(cmd runCommand) {
	r.mu.Lock()
	r.queue = append(r.queue, cmd)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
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
		switch cmd.kind {
		case commandMessage:
			r.runTurn(cmd)
		case commandSubmit:
			r.submit()
		case commandNote:
			r.mu.Lock()
			r.note = cmd.text
			if cmd.delivered {
				r.requests = nil
				r.worklog.reset()
			}
			r.mu.Unlock()
		}
		if r.ctx.Err() != nil {
			return
		}
		r.settle()
	}
}

// settle moves the session to awaiting_input once the mailbox is empty. The
// state is written from the loop only, so it cannot race the next turn.
func (r *interactiveRun) settle() {
	r.mu.Lock()
	if len(r.queue) > 0 {
		r.mu.Unlock()
		return
	}
	wasBusy := r.busy != activityIdle
	r.busy = activityIdle
	note := r.note
	r.mu.Unlock()
	if note == "" {
		note = "Waiting for input"
	}
	r.s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateAwaitingInput, note)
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
func (r *interactiveRun) runTurn(cmd runCommand) agent.TurnOutcome {
	s, log := r.s, r.log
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
		end(session.TurnOutcomeFailed, "the session has no VM", "Turn failed: the session has no VM")
		return ""
	}
	if r.tracker.OverBudget() {
		msg := fmt.Sprintf("the session's cost budget of $%.2f is spent", r.costLimits.MaxCostUSD)
		end(session.TurnOutcomeFailed, msg, "Turn not run: "+msg)
		return ""
	}

	msg := cmd.prepared
	if msg == nil {
		if cmd.first {
			msg = &agent.UserMessage{Text: cmd.text, Attachments: cmd.files}
		} else {
			prepared, err := r.prepareMessage(r.ctx, conv, sb, cmd.text, cmd.files)
			if err != nil {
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
	r.mu.Unlock()
	res, err := conv.RunTurn(ctx, *msg)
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

	if err != nil {
		errText := err.Error()
		if errors.Is(cause, cost.ErrBudgetExceeded) {
			errText = fmt.Sprintf("the session's cost budget of $%.2f is spent", r.costLimits.MaxCostUSD)
		}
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

// afterTurn makes the end of a turn durable: the workspace as a checkpoint
// commit in the host clone, the agent's state in the session store. A failure
// here is logged and the session goes on; the previous checkpoint is still
// there.
func (r *interactiveRun) afterTurn(turn int) {
	s, log := r.s, r.log
	r.mu.Lock()
	cp, conv := r.checkpointer, r.conv
	r.mu.Unlock()

	if cp != nil {
		sha, _, err := cp.checkpointTurn(r.termCtx, fmt.Sprintf("kvarn: checkpoint after turn %d", turn))
		if err != nil {
			log.Error("failed to checkpoint the turn", "turn", turn, "error", err)
		} else {
			r.mu.Lock()
			r.checkpoint = sha
			r.mu.Unlock()
			changed := 0
			if _, paths, err := gitscm.DiffCommits(r.termCtx, r.clonePath, r.baseCommit, sha); err == nil {
				changed = len(paths)
			}
			if err := r.saveSuspendInfo(); err != nil {
				log.Warn("failed to record the checkpoint", "error", err)
			}
			s.sessionMgr.EmitEvent(r.termCtx, r.id, session.CheckpointEvent{
				SessionID: r.id, Turn: turn, Commit: sha, ChangedFiles: changed,
			})
		}
	}

	if conv != nil {
		state, err := conv.ExportState()
		if err == nil {
			state, err = gzipBytes(state)
		}
		if err == nil {
			err = s.sessionMgr.PutTranscript(r.termCtx, r.id, state)
		}
		if err != nil {
			log.Error("failed to store the conversation", "turn", turn, "error", err)
		}
	}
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
// the message went into the running turn. Otherwise the message waits in the
// mailbox and starts a turn of its own.
func (r *interactiveRun) sendMessage(ctx context.Context, text string, files []attachment.File) bool {
	r.mu.Lock()
	r.requests = append(r.requests, text)
	conv, sb, active := r.conv, r.sandbox, r.turnActive
	r.mu.Unlock()

	cmd := runCommand{kind: commandMessage, text: text, files: files}
	if active && conv != nil && sb != nil {
		msg, err := r.prepareMessage(ctx, conv, sb, text, files)
		if err == nil {
			if conv.Enqueue(*msg) {
				return true
			}
			cmd.prepared = msg
		} else {
			r.log.Warn("could not prepare the message for the running turn; it starts the next one", "error", err)
		}
	}
	r.mu.Lock()
	if r.started && r.busy == activityIdle {
		// Reserved now, so a submit that arrives before the loop wakes sees a
		// busy session.
		r.busy = activityTurn
	}
	r.mu.Unlock()
	r.push(cmd)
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
// with nothing else to do. It returns why it refused otherwise.
func (r *interactiveRun) requestSubmit() error {
	if r.s.deliveries.owns(r.id) {
		return errors.New("the previous submit is still being delivered; wait for it to finish")
	}
	r.mu.Lock()
	if !r.started || r.busy != activityIdle || len(r.queue) > 0 {
		r.mu.Unlock()
		return errors.New("a turn is running; interrupt it or wait for it to end")
	}
	r.busy = activitySubmit
	r.mu.Unlock()
	r.push(runCommand{kind: commandSubmit})
	return nil
}

// teardown ends the run after its context was cancelled. A close by the user
// (EndSession, CancelJob) removes the session's work from the host and records
// the final state. Any other cancel is this process shutting down: the work
// stays on disk and the session stays as it is, for startup reconciliation to
// suspend.
func (r *interactiveRun) teardown() {
	s := r.s
	cause := context.Cause(r.ctx)
	r.detach()

	modeName := r.mode.Name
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
