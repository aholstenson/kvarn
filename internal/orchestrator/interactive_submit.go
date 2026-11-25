package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/aholstenson/kvarn/internal/agent"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// errSubmitStopped is a submit whose validation fix turn did not end with a
// reply: the agent asked a question, was interrupted, or failed.
var errSubmitStopped = errors.New("the agent did not finish fixing the validation failures")

// submit validates the session's work, summarizes it and delivers it the way
// a one-shot run delivers: a new pull request the first time, a follow-up
// commit onto it after. The turns since the last submit become one commit;
// the per-turn checkpoints stay internal to the host clone.
//
// The session stays open whatever happens: a submit that fails says why and
// the session waits for input again. The VM stays up, because the user may
// keep working after the submit, and the host clone stays, because the next
// submit builds on it. The delivery works on a copy of the clone, so the
// delivery worker can keep that copy for as long as its retries take.
func (r *interactiveRun) submit() {
	s, log := r.s, r.log
	note := func(msg string) {
		r.mu.Lock()
		r.note = msg
		r.mu.Unlock()
	}

	r.mu.Lock()
	conv, sb := r.conv, r.sandbox
	r.mu.Unlock()
	if conv == nil || sb == nil {
		note("Submit failed: the session has no VM")
		return
	}
	if r.tracker.OverBudget() {
		note(fmt.Sprintf("Submit refused: the session's cost budget of $%.2f is spent", r.costLimits.MaxCostUSD))
		return
	}

	loop := &validationLoop{
		sessionID:    r.id,
		mode:         r.mode,
		sandbox:      sb,
		cfg:          withRequestValidation(r.cfg, r.spec.validation),
		judge:        agent.PromptJudge(conv, r.baseCommit),
		maxRetries:   r.costLimits.MaxValidationRetries,
		gateOnDiff:   r.mode.WritesChanges,
		skipFirstFix: true,
		tracker:      r.tracker,
		log:          log,
		// A failure goes back to the agent as a turn of its own, so the user
		// sees the fix happen like any other turn.
		fix: func(_ context.Context, _ int, followup string) error {
			if outcome := r.runTurn(runCommand{kind: commandMessage, text: followup}); outcome != agent.OutcomeReply {
				return errSubmitStopped
			}
			return nil
		},
	}
	outcome, err := loop.run(r.ctx, s)
	if r.ctx.Err() != nil {
		return
	}
	var runErr *validationRunError
	switch {
	case errors.Is(err, errSubmitStopped):
		note("Submit stopped: " + err.Error())
		return
	case errors.As(err, &runErr):
		note("Submit failed: " + runErr.Error())
		return
	case err != nil:
		note("Submit stopped: " + err.Error())
		return
	case outcome.requiredFailed:
		note("Submit stopped: required validation steps failed")
		return
	}

	result := r.summarize(conv)
	if result != nil && result.Description != "" {
		if err := s.sessionMgr.SetResult(r.termCtx, r.id, result.Description); err != nil {
			log.Warn("failed to record the submit's result", "error", err)
		}
	}

	if err := r.deliver(conv, result, outcome); err != nil {
		log.Error("submit failed", "error", err)
		note("Submit failed: " + err.Error())
	}
}

// summarize writes the title and description of the submit. A mode that does
// not commit delivers the agent's own last answer instead.
func (r *interactiveRun) summarize(conv agent.InteractiveConversation) *agent.Result {
	ctx, done := r.beginStep()
	defer done()
	s := r.s
	s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateSubmitting, "Summarizing the changes")
	result, err := conv.Summarize(ctx)
	s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
	if err != nil {
		r.log.Warn("failed to summarize the session; using defaults", "error", err)
		return &agent.Result{
			Title:       "Apply agent changes",
			Description: "Automated changes by kvarn agent.",
		}
	}
	return result
}

// deliver hands the work since the last submit to the delivery path. It
// returns an error only for a failure before the delivery worker has it; the
// worker reports its own outcome through noteInteractiveDelivery.
func (r *interactiveRun) deliver(conv agent.InteractiveConversation, result *agent.Result, outcome validationOutcome) error {
	s, log := r.s, r.log
	parent, pr, err := r.submitBase()
	if err != nil {
		return err
	}
	r.mu.Lock()
	checkpoint := r.checkpoint
	requests := strings.Join(r.requests, "\n\n")
	r.mu.Unlock()

	if r.mode.WritesChanges() {
		paths, err := gitscm.ChangedPaths(r.termCtx, r.clonePath, parent, checkpoint)
		if err != nil {
			return fmt.Errorf("compare with the last submit: %w", err)
		}
		if len(paths) == 0 {
			r.mu.Lock()
			r.note = "Nothing new to submit"
			r.mu.Unlock()
			return nil
		}
	}

	// The copy holds the newest checkpoint in its worktree with HEAD at the
	// last submitted commit, so the commit the delivery makes is the squash of
	// every turn since.
	copyDir, err := s.deliveries.newCloneDir()
	if err != nil {
		return fmt.Errorf("prepare the delivery: %w", err)
	}
	handedOff := false
	defer func() {
		if !handedOff {
			_ = os.RemoveAll(copyDir)
		}
	}()
	if err := gitscm.CopyRepo(r.termCtx, r.clonePath, copyDir); err != nil {
		return fmt.Errorf("prepare the delivery: %w", err)
	}
	if err := gitscm.ResetWorktree(r.termCtx, copyDir, checkpoint); err != nil {
		return fmt.Errorf("prepare the delivery: %w", err)
	}
	if err := gitscm.DetachHead(r.termCtx, copyDir, parent); err != nil {
		return fmt.Errorf("prepare the delivery: %w", err)
	}

	reviser, _ := conv.(agent.PullRequestReviser)
	plan, extras, err := s.prepareDelivery(r.ctx, deliveryRequest{
		mode:        r.mode,
		sessionID:   r.id,
		sandbox:     &commitChanges{repoDir: copyDir, from: parent, to: checkpoint},
		forgeImpl:   r.fr.impl,
		proj:        r.spec.proj,
		cfg:         r.cfg,
		agentResult: result,
		baseBranch:  r.branch,
		cloneURL:    r.fr.cloneURL,
		cloneDir:    copyDir,
		creds:       r.fr.creds,
		pr:          pr,
		userPrompt:  requests,
		metadata:    r.spec.metadata,
		worklog:     r.worklog.snapshot(),
		reviser:     reviser,
		valResult:   outcome.result,
		cost:        r.tracker.Snapshot(),
		behavior:    r.prBehavior,
		log:         log,
	})
	if err != nil {
		return err
	}
	if plan == nil {
		r.mu.Lock()
		r.note = "Submit delivered nothing: the mode delivers nowhere, or the project has no forge to deliver to"
		r.mu.Unlock()
		return nil
	}
	plan.Interactive = true
	plan.ClonePath = r.clonePath

	if plan.Push != nil {
		// The squash commit comes back into the host clone now, before the
		// delivery worker takes the copy away, so it is there to build on
		// once the delivery lands.
		if err := gitscm.FetchRef(r.termCtx, r.clonePath, copyDir, "refs/heads/"+plan.Push.Branch, submittingRef); err != nil {
			return fmt.Errorf("keep the submitted commit: %w", err)
		}
	}

	extras.settle = func() {
		s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
	}
	extras.jobCtx = r.ctx
	handedOff = true
	if s.deliveries.start(plan, copyDir, extras, log) {
		r.mu.Lock()
		r.note = "Submitted; the delivery waits to try again"
		r.mu.Unlock()
	}
	return nil
}

// submitBase reads what the next submit builds on: the commit the forge has
// from the last submit (the session's base commit before the first), and the
// pull request to commit onto, if there is one yet.
func (r *interactiveRun) submitBase() (string, *prTarget, error) {
	sess, err := r.s.sessionMgr.Get(r.termCtx, r.id)
	if err != nil {
		return "", nil, fmt.Errorf("read the session: %w", err)
	}
	parent := r.baseCommit
	if sha, err := gitscm.ResolveRef(r.termCtx, r.clonePath, submittedRef); err == nil {
		parent = sha
	}
	if sess.PRRef == "" {
		return parent, nil, nil
	}
	pr := &prTarget{ref: sess.PRRef, headBranch: sess.HeadBranch, headSHA: parent, url: sess.PullRequestURL}
	if spec := r.spec.pr; spec != nil {
		if pr.headBranch == "" {
			pr.headBranch = spec.headBranch
		}
		if pr.url == "" {
			pr.url = spec.url
		}
	}
	return parent, pr, nil
}

// commitChanges is the change between two commits of a delivery copy, in the
// shape the delivery path reads from a sandbox. The copy's worktree already
// holds the newer commit, so there is nothing to extract.
type commitChanges struct {
	repoDir  string
	from, to string
}

func (c *commitChanges) ChangedFiles(ctx context.Context) ([]string, error) {
	return gitscm.ChangedPaths(ctx, c.repoDir, c.from, c.to)
}

func (c *commitChanges) ExtractChanges(context.Context, string) error { return nil }

// noteInteractiveDelivery records how an interactive session's delivery
// ended. The session is not finished by it: a live run shows the note when it
// next waits for input, and a session without a live run keeps its state and
// only changes its message. A landed delivery also moves submittedRef in the
// host clone, so the next submit builds on what the forge now has.
func (s *Service) noteInteractiveDelivery(plan *deliveryPlan, res attemptResult, deliverErr error) {
	ctx := context.Background()
	var msg string
	switch res {
	case attemptDelivered:
		if plan.Push != nil && plan.ClonePath != "" {
			if err := gitscm.SetRef(ctx, plan.ClonePath, submittedRef, plan.Push.Commit); err != nil {
				slog.Warn("could not record the submitted commit", "session_id", plan.SessionID, "error", err)
			}
		}
		url := plan.Progress.PRURL
		if url == "" && plan.Push != nil {
			url = plan.Push.PRURL
		}
		msg = "Submitted"
		if url != "" {
			msg = "Submitted: " + url
		}
	case attemptCancelled:
		msg = "Delivery cancelled"
	default:
		msg = "Delivery failed: " + describeDeliveryError(deliverErr)
	}
	s.noteInteractive(plan.SessionID, msg, res == attemptDelivered)
}

// noteInteractive changes the message an interactive session shows, without
// changing its state.
func (s *Service) noteInteractive(sessionID, msg string, delivered bool) {
	if r := s.interactiveRunFor(sessionID); r != nil {
		if r.push(runCommand{kind: commandNote, text: msg, delivered: delivered}) == nil {
			return
		}
	}
	ctx := context.Background()
	sess, err := s.sessionMgr.Get(ctx, sessionID)
	if err != nil || sess.State.IsTerminal() {
		return
	}
	_ = s.sessionMgr.UpdateState(ctx, sessionID, sess.State, msg)
}
