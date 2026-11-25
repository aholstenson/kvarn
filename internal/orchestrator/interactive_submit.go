package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/cost"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// errSubmitStopped is a submit whose validation fix turn did not end with a
// reply: the agent asked a question, was interrupted, or failed.
var errSubmitStopped = errors.New("the agent did not finish fixing the validation failures")

// errSubmitBudget is a submit whose validation fix turn the session budget
// stopped.
var errSubmitBudget = errors.New("the session's budget ran out while the agent fixed the validation failures; raise the budget and submit again")

// Defaults for a submit that has no summary from the agent.
const (
	defaultSubmitTitle       = "Apply agent changes"
	defaultSubmitDescription = "Automated changes by kvarn agent."
	// budgetSummaryNote is added to the description when the summary was not
	// written because the session's budget was spent.
	budgetSummaryNote = "No summary was written: the session's budget was spent."
)

// submit validates the session's work, summarizes it and delivers it the way
// a one-shot run delivers: a new pull request the first time, a follow-up
// commit onto it after. The turns since the last submit become one commit;
// the per-turn checkpoints stay internal to the host clone.
//
// A session whose budget is spent can still submit, because ending it would
// otherwise throw away paid work. Nothing that costs model money runs then:
// no fix turn after a failed validation, no prompt validation step, no
// summary and no revision of the pull request text. The required command
// steps still run, and a failure still stops the submit.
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
	overBudget := r.tracker.OverBudget()
	if overBudget {
		log.Info("submitting over budget: no fix turns, prompt checks or summary")
	}

	loop := &validationLoop{
		sessionID:    r.id,
		mode:         r.mode,
		sandbox:      sb,
		cfg:          withRequestValidation(r.cfg, r.spec.validation),
		maxRetries:   r.costLimits.MaxValidationRetries,
		gateOnDiff:   r.mode.WritesChanges,
		skipFirstFix: true,
		tracker:      r.tracker,
		log:          log,
	}
	if !overBudget {
		loop.judge = agent.PromptJudge(conv, r.baseCommit)
		// A failure goes back to the agent as a turn of its own, so the user
		// sees the fix happen like any other turn.
		loop.fix = func(_ context.Context, _ int, followup string) error {
			if outcome := r.runTurn(runCommand{kind: commandMessage, text: followup}); outcome != agent.OutcomeReply {
				if r.tracker.OverBudget() {
					return errSubmitBudget
				}
				return errSubmitStopped
			}
			return nil
		}
	}
	outcome, err := loop.run(r.ctx, s)
	if r.ctx.Err() != nil {
		return
	}
	var runErr *validationRunError
	switch {
	case errors.Is(err, errSubmitStopped), errors.Is(err, errSubmitBudget):
		note("Submit stopped: " + err.Error())
		return
	case errors.As(err, &runErr):
		note("Submit failed: " + runErr.Error())
		return
	case overBudget && errors.Is(err, errValidationExhausted):
		note("Submit stopped: required validation steps failed, and the session's budget is spent, so the agent cannot fix them; raise the budget and submit again")
		return
	case err != nil:
		note("Submit stopped: " + err.Error())
		return
	case outcome.requiredFailed:
		note("Submit stopped: required validation steps failed")
		return
	}

	// The submit delivers a checkpoint commit, so the workspace that passed
	// validation becomes one now: a turn whose own checkpoint failed would
	// otherwise be left out, and so would files the validation steps wrote.
	r.mu.Lock()
	previous := r.checkpoint
	r.mu.Unlock()
	sha, err := r.persist(r.termCtx, "kvarn: checkpoint before submit")
	if err != nil {
		note("Submit failed: the newest work could not be stored: " + err.Error())
		return
	}
	if sha != previous {
		r.emitCheckpoint(r.currentTurnNumber(), sha)
	}

	var result *agent.Result
	if r.tracker.OverBudget() {
		result = &agent.Result{Title: defaultSubmitTitle, Description: defaultSubmitDescription + "\n\n" + budgetSummaryNote}
	} else {
		result = r.summarize(conv)
	}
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

// summarize writes the title and description of the submit. A summary that
// fails gives the default text; one the budget stopped says so.
func (r *interactiveRun) summarize(conv agent.InteractiveConversation) *agent.Result {
	ctx, done := r.beginStep()
	defer done()
	s := r.s
	s.sessionMgr.UpdateState(r.termCtx, r.id, session.StateSubmitting, "Summarizing the changes")
	result, err := conv.Summarize(ctx)
	s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
	if err != nil {
		r.log.Warn("failed to summarize the session; using defaults", "error", err)
		description := defaultSubmitDescription
		if errors.Is(context.Cause(ctx), cost.ErrBudgetExceeded) {
			description += "\n\n" + budgetSummaryNote
		}
		return &agent.Result{Title: defaultSubmitTitle, Description: description}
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
	texts := make([]string, len(r.requests))
	var requestsThrough int64
	for i, req := range r.requests {
		texts[i] = req.text
		requestsThrough = max(requestsThrough, req.seq)
	}
	r.mu.Unlock()
	requests := strings.Join(texts, "\n\n")
	worklog := r.worklog.snapshot()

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

	// A revision of the pull request text is a model call, which a spent
	// budget does not allow.
	var reviser agent.PullRequestReviser
	if !r.tracker.OverBudget() {
		reviser, _ = conv.(agent.PullRequestReviser)
	}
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
		worklog:     worklog,
		reviser:     reviser,
		valResult:   outcome.result,
		branchTaken: func(branch string) bool {
			_, err := gitscm.ResolveRef(r.termCtx, r.clonePath, abandonedRefPrefix+branch)
			return err == nil
		},
		cost:     r.tracker.Snapshot(),
		behavior: r.prBehavior,
		log:      log,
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
	plan.RequestsThrough = requestsThrough
	plan.WorklogEntries = len(worklog)
	plan.RunToken = r.runToken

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
		// The clone is gone when the session ended while its delivery was
		// under way; nothing builds on it then.
		if plan.Push != nil && plan.ClonePath != "" && dirExists(plan.ClonePath) {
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
		if plan.Push != nil && plan.Progress.Pushed {
			msg += recoverPushedDelivery(ctx, plan)
		}
	}
	var delivered *deliveredWork
	if res == attemptDelivered {
		delivered = &deliveredWork{
			requestsThrough: plan.RequestsThrough,
			worklogEntries:  plan.WorklogEntries,
			runToken:        plan.RunToken,
		}
	}
	s.noteInteractive(plan.SessionID, msg, delivered)
}

// recoverPushedDelivery makes the next submit of a session work after a
// delivery that failed for good once its commit was on the forge. Without
// this the next submit would build on the commit before, which the forge
// refuses as a push that is not a fast-forward, or as a pull request that
// moved. It returns what the user is told, to follow the error.
//
// A commit that reached a pull request is where the next submit continues
// from, as after a delivery that landed. A branch pushed without a pull
// request is left alone, and the next submit opens its pull request from a
// new branch. The delivery worker records that branch in the session store,
// and the sweep in branchsweep.go deletes it from the forge later.
func recoverPushedDelivery(ctx context.Context, plan *deliveryPlan) string {
	if plan.ClonePath == "" || !dirExists(plan.ClonePath) {
		return ""
	}
	log := slog.With("session_id", plan.SessionID, "branch", plan.Push.Branch)
	if plan.Push.PRRef != "" || plan.Progress.PRRef != "" {
		if err := gitscm.SetRef(ctx, plan.ClonePath, submittedRef, plan.Push.Commit); err != nil {
			log.Warn("could not record the pushed commit", "error", err)
			return ""
		}
		return "; the commit is on the pull request, and the next submit continues from it"
	}
	if err := gitscm.SetRef(ctx, plan.ClonePath, abandonedRefPrefix+plan.Push.Branch, plan.Push.Commit); err != nil {
		log.Warn("could not record the pushed branch", "error", err)
		return ""
	}
	return fmt.Sprintf("; branch %s was pushed without a pull request, and the next submit opens one from a new branch", plan.Push.Branch)
}

// dirExists reports whether path is a directory.
func dirExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// noteInteractive changes the message an interactive session shows, without
// changing its state. delivered, when set, is the work a landed delivery
// carried.
func (s *Service) noteInteractive(sessionID, msg string, delivered *deliveredWork) {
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
