package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/agent/cost"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// submitOptions are the choices that a user makes for one submit.
type submitOptions struct {
	// revisePRText lets the submit revise the title and description of the
	// session's pull request also where a person wrote or edited them.
	revisePRText bool
}

// errSubmitStopped is a submit whose validation fix turn did not end with a
// reply: the agent asked a question, was interrupted, or failed.
var errSubmitStopped = errors.New("the agent did not finish fixing the validation failures")

// errSubmitBudget is a submit whose validation fix turn the session budget
// stopped.
var errSubmitBudget = errors.New("the session's budget ran out while the agent fixed the validation failures; raise the budget and submit again")

// errCommitStopped is a submit whose commit reminder turn did not end with a
// reply.
var errCommitStopped = errors.New("the agent did not finish committing its changes")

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
// commit onto it after.
//
// A chat that keeps the guest's commits (syncsGit) delivers the agent's own
// commits as they are. In order:
//
//  1. Changes the agent did not commit get one reminder turn to commit them.
//  2. The validation runs, and each fix turn is told to commit its fix.
//  3. The workspace is stored, and its tree is the tree that passed.
//  4. The guest's history must contain what was delivered before, and its
//     new commits must pass the commit checks. A failure gets one fix turn
//     for each kind of problem, then the submit is refused. A fix turn can
//     change files, so after it the submit goes back to step 2.
//  5. The delivery pushes the agent's commits, with one host commit on top
//     for changes that are still not committed. An agent that made no
//     commits gets one squash commit with the summary title instead. The
//     pushed commit must have the tree from step 3, else the submit fails.
//  6. A commit that the host made goes back into the guest's history.
//
// Any other chat squashes the turns since the last submit into one commit;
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
//
// Every way out of submit reports one SubmitResult for submitID, except a
// hand-off to the delivery worker, which then reports the outcome itself.
func (r *interactiveRun) submit(submitID string, opts submitOptions) {
	s, log := r.s, r.log
	end := func(outcome session.SubmitOutcome, msg string) {
		r.endSubmit(submitID, outcome, msg)
	}
	interrupted := func() {
		r.emitSubmitResult(submitID, session.SubmitInterrupted, r.interruptedSubmitMessage())
	}

	r.mu.Lock()
	conv, sb := r.conv, r.sandbox
	r.mu.Unlock()
	if conv == nil || sb == nil {
		end(session.SubmitFailed, "Submit failed: the session has no VM")
		return
	}
	if r.syncsGit() {
		err := r.remindToCommit(sb)
		if r.ctx.Err() != nil {
			interrupted()
			return
		}
		switch {
		case errors.Is(err, errCommitStopped):
			end(session.SubmitStopped, "Submit stopped: "+err.Error())
			return
		case err != nil:
			end(session.SubmitFailed, "Submit failed: "+err.Error())
			return
		}
	}
	overBudget := r.tracker.OverBudget()
	if overBudget {
		log.Info("submitting over budget: no fix turns, prompt checks or summary")
	}

	// The validation fix turns of all rounds share one limit, so a history
	// fix that leads back to the validation does not give it new retries.
	maxRetries := r.costLimits.MaxValidationRetries
	validationFixes := 0
	loop := &validationLoop{
		sessionID:    r.id,
		mode:         r.mode,
		sandbox:      sb,
		cfg:          withRequestValidation(r.cfg, r.spec.validation),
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
			validationFixes++
			if r.syncsGit() {
				followup += "\n\n" + fixCommitSentence
			}
			if outcome := r.runTurn(runCommand{kind: commandMessage, text: followup}); outcome != agent.OutcomeReply {
				if r.tracker.OverBudget() {
					return errSubmitBudget
				}
				return errSubmitStopped
			}
			return nil
		}
	}

	var (
		outcome       validationOutcome
		validatedTree string
		fixes         historyFixes
	)
	for {
		loop.maxRetries = max(0, maxRetries-validationFixes)
		var err error
		outcome, err = loop.run(r.ctx, s)
		if r.ctx.Err() != nil {
			interrupted()
			return
		}
		var runErr *validationRunError
		switch {
		case errors.Is(err, errSubmitStopped), errors.Is(err, errSubmitBudget):
			end(session.SubmitStopped, "Submit stopped: "+err.Error())
			return
		case errors.As(err, &runErr):
			end(session.SubmitFailed, "Submit failed: "+runErr.Error())
			return
		case overBudget && errors.Is(err, errValidationExhausted):
			end(session.SubmitStopped, "Submit stopped: required validation steps failed, and the session's budget is spent, so the agent cannot fix them; raise the budget and submit again")
			return
		case err != nil:
			end(session.SubmitStopped, "Submit stopped: "+err.Error())
			return
		case outcome.requiredFailed:
			end(session.SubmitStopped, "Submit stopped: required validation steps failed")
			return
		}

		// The submit delivers a checkpoint commit, so the workspace that
		// passed validation becomes one now: a turn whose own checkpoint
		// failed would otherwise be left out, and so would files the
		// validation steps wrote. Its tree is what the delivery must push.
		previous := r.currentCheckpoint()
		sha, err := r.persist(r.termCtx, "kvarn: checkpoint before submit")
		if err != nil {
			end(session.SubmitFailed, "Submit failed: the newest work could not be stored: "+err.Error())
			return
		}
		if sha != previous {
			r.emitCheckpoint(r.currentTurnNumber(), sha)
		}
		validatedTree, err = gitscm.TreeOf(r.termCtx, r.clonePath, sha)
		if err != nil {
			end(session.SubmitFailed, "Submit failed: "+err.Error())
			return
		}
		if !r.syncsGit() {
			break
		}

		fix, refusal, err := r.checkHistory(sb, &fixes)
		if r.ctx.Err() != nil {
			interrupted()
			return
		}
		switch {
		case err != nil:
			end(session.SubmitFailed, "Submit failed: "+err.Error())
			return
		case refusal != "":
			end(session.SubmitStopped, refusal)
			return
		case fix == "":
			// The history can be delivered. A commit the check gave the
			// guest holds the same tree, so validatedTree still holds.
		default:
			// The fix turn can change any file, so its result goes through
			// the validation again before anything is delivered.
			r.runTurn(runCommand{kind: commandMessage, text: fix})
			if r.ctx.Err() != nil {
				interrupted()
				return
			}
			continue
		}
		break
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

	if err := r.deliver(submitID, opts, sb, conv, result, outcome, validatedTree); err != nil {
		log.Error("submit failed", "error", err)
		end(session.SubmitFailed, "Submit failed: "+err.Error())
	}
}

// endSubmit records how a submit ended before the delivery worker had it:
// the session shows msg when it next waits, and a SubmitResult reports the
// outcome. A submit that failed because the session is closing reports
// SubmitInterrupted, because the failure only follows from the close.
func (r *interactiveRun) endSubmit(submitID string, outcome session.SubmitOutcome, msg string) {
	r.setNote(msg)
	if outcome == session.SubmitFailed && r.ctx.Err() != nil {
		outcome, msg = session.SubmitInterrupted, r.interruptedSubmitMessage()
	}
	r.emitSubmitResult(submitID, outcome, msg)
}

// emitSubmitResult reports an outcome of a submit that has no delivery
// details.
func (r *interactiveRun) emitSubmitResult(submitID string, outcome session.SubmitOutcome, msg string) {
	r.s.emitSubmitResult(session.SubmitResultEvent{SessionID: r.id, SubmitID: submitID, Outcome: outcome, Message: msg})
}

// interruptedSubmitMessage says why a submit ended without a delivery when
// the run's context ended under it.
func (r *interactiveRun) interruptedSubmitMessage() string {
	cause := context.Cause(r.ctx)
	if errors.Is(cause, errSessionEnded) || errors.Is(cause, errJobCancelled) {
		return "Submit interrupted: the session closed before the delivery started"
	}
	return "Submit interrupted: the host stopped before the delivery started; submit again once the session resumes"
}

// interruptWaitingSubmits reports the submits that are still in the mailbox,
// or held for a drain, when the run ends. No later process runs them, so
// without this their clients would wait for a result that never comes.
func (r *interactiveRun) interruptWaitingSubmits() {
	r.mu.Lock()
	var ids []string
	for _, cmds := range [][]runCommand{r.queue, r.held} {
		for _, cmd := range cmds {
			if cmd.kind == commandSubmit {
				ids = append(ids, cmd.submitID)
			}
		}
	}
	r.mu.Unlock()
	for _, id := range ids {
		r.emitSubmitResult(id, session.SubmitInterrupted, r.interruptedSubmitMessage())
	}
}

// emitSubmitResult records a SubmitResult. A failure is only logged: the
// session's state message says the same thing.
func (s *Service) emitSubmitResult(ev session.SubmitResultEvent) {
	if err := s.sessionMgr.EmitEvent(context.Background(), ev.SessionID, ev); err != nil {
		slog.Warn("could not record the submit result",
			"session_id", ev.SessionID, "submit_id", ev.SubmitID, "outcome", ev.Outcome, "error", err)
	}
}

// newSubmitID makes the ID of one submit.
func newSubmitID() string {
	return newRunToken()
}

// submitWaitsNote is what the session shows when the first attempt of a
// delivery did not land and the delivery goes on after the submit.
const submitWaitsNote = "Submitted; the delivery waits to try again"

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
// validatedTree is the tree that the last validation and history check saw;
// the commit to push must have exactly that tree.
func (r *interactiveRun) deliver(submitID string, opts submitOptions, sb Sandbox, conv agent.InteractiveConversation, result *agent.Result, outcome validationOutcome, validatedTree string) error {
	s, log := r.s, r.log
	parent, pr, err := r.submitBase()
	if err != nil {
		return err
	}
	r.mu.Lock()
	checkpoint, head := r.checkpoint, r.head
	// The agent's own commits are delivered as they are. Without any, the
	// workspace becomes one squash commit, as for a chat whose guest makes
	// no commits.
	ownCommits := r.syncsGit() && head != parent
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
		if len(paths) == 0 && !ownCommits {
			r.endSubmit(submitID, session.SubmitNothingNew, "Nothing new to submit")
			return nil
		}
	}

	// The copy's HEAD is the last submitted commit, and the delivery commits
	// the tree of the newest checkpoint on top of it: the squash of every
	// turn since. With the agent's own commits, HEAD is the agent's head
	// instead, so the delivery commits only what the agent left uncommitted,
	// or nothing when the head already has that tree.
	//
	// The commit is made from objects only (gitscm.CommitTree), and the copy
	// has no checkout. So no host git config, .gitattributes filter,
	// end-of-line conversion or .gitignore rule acts on the guest's content,
	// and the pushed tree is the tree that the submit checked.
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
	tip := parent
	if ownCommits {
		tip = head
	}
	if err := gitscm.DetachHead(r.termCtx, copyDir, tip); err != nil {
		return fmt.Errorf("prepare the delivery: %w", err)
	}
	checkpoints := 0
	if ownCommits {
		checkpoints = 1
	}

	// A revision of the pull request text is a model call, which a spent
	// budget does not allow.
	var reviser agent.PullRequestReviser
	reviserMissing := ""
	if r.tracker.OverBudget() {
		reviserMissing = "the session's budget is spent"
	} else {
		reviser, _ = conv.(agent.PullRequestReviser)
	}
	plan, extras, err := s.prepareDelivery(r.ctx, deliveryRequest{
		mode:           r.mode,
		sessionID:      r.id,
		sandbox:        &commitChanges{repoDir: copyDir, from: parent, to: checkpoint},
		forgeImpl:      r.fr.impl,
		proj:           r.spec.proj,
		cfg:            r.cfg,
		agentResult:    result,
		baseBranch:     r.branch,
		cloneURL:       r.fr.cloneURL,
		cloneDir:       copyDir,
		creds:          r.fr.creds,
		pr:             pr,
		userPrompt:     requests,
		metadata:       r.spec.metadata,
		worklog:        worklog,
		reviser:        reviser,
		revisePRText:   opts.revisePRText,
		reviserMissing: reviserMissing,
		valResult:      outcome.result,
		branchTaken: func(branch string) bool {
			_, err := gitscm.ResolveRef(r.termCtx, r.clonePath, abandonedRefPrefix+branch)
			return err == nil
		},
		cost:        r.tracker.Snapshot(),
		behavior:    r.prBehavior,
		ownCommits:  ownCommits,
		commitTree:  checkpoint,
		checkpoints: checkpoints,
		log:         log,
	})
	if err != nil {
		return err
	}
	if plan == nil {
		r.endSubmit(submitID, session.SubmitNothingDelivered, "Submit delivered nothing: the mode delivers nowhere, or the project has no forge to deliver to")
		return nil
	}
	if plan.Push != nil {
		if err := checkDeliveredTree(r.termCtx, copyDir, plan.Push.Commit, validatedTree); err != nil {
			return err
		}
	}
	plan.Interactive = true
	plan.SubmitID = submitID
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
		// A commit the host made holds the guest's worktree. The guest gets
		// it in its history now, so the agent's next commits build on what
		// the forge gets, and nothing is left to commit. When this fails,
		// the agent can still merge the commit from origin later.
		if r.syncsGit() && plan.Push.Commit != head {
			if err := r.adoptHostCommit(r.termCtx, sb, plan.Push.Commit); err != nil {
				log.Warn("the guest did not take the commit the host made", "commit", plan.Push.Commit, "error", err)
			}
		}
	}

	extras.settle = func() {
		s.sessionMgr.UpdateCost(r.termCtx, r.id, r.tracker.Snapshot())
	}
	extras.jobCtx = r.ctx
	handedOff = true
	// From here the delivery worker reports the results of the submit.
	if s.deliveries.start(plan, copyDir, extras, log) {
		r.setNote(submitWaitsNote)
	}
	return nil
}

// remindToCommit stores the newest work and, when the workspace has changes
// that are not committed, runs one turn that asks the agent to commit them.
// A spent budget skips the turn: the changes then become the host's commit.
// It returns errCommitStopped when the turn did not end with a reply.
func (r *interactiveRun) remindToCommit(sb Sandbox) error {
	previous := r.currentCheckpoint()
	sha, err := r.persist(r.termCtx, "kvarn: checkpoint before submit")
	if err != nil {
		return fmt.Errorf("the newest work could not be stored: %w", err)
	}
	if sha != previous {
		r.emitCheckpoint(r.currentTurnNumber(), sha)
	}
	if _, wip := r.currentHead(); wip == "" || r.tracker.OverBudget() {
		return nil
	}
	status := r.guestStatus(r.termCtx, sb)
	outcome := r.runTurn(runCommand{kind: commandMessage, text: coding.CommitReminder(status)})
	if outcome != agent.OutcomeReply && !r.tracker.OverBudget() {
		return errCommitStopped
	}
	return nil
}

// historyFixes records which kinds of history problem a submit already gave
// the agent a fix turn for. Each kind gets one. regiven records that the
// submit already tried to give the guest a delivered commit again.
type historyFixes struct {
	history, commits, regiven bool
}

// checkHistory checks the agent's history before a submit delivers it: it
// must contain the commit that the forge has from the last submit, and its
// new commits must pass the commit checks. It runs no turn itself. It
// returns the text of a fix turn when the agent can still fix a problem, the
// refusal that the user sees when a problem remains after its fix turn, or
// neither when the history can be delivered.
func (r *interactiveRun) checkHistory(sb Sandbox, fixes *historyFixes) (fix, refusal string, err error) {
	ctx := r.termCtx
	from, _, err := r.submitBase()
	if err != nil {
		return "", "", err
	}
	head, _ := r.currentHead()
	ok, err := gitscm.IsAncestor(ctx, r.clonePath, from, head)
	if err != nil {
		return "", "", fmt.Errorf("compare with the last submit: %w", err)
	}
	if !ok && !fixes.regiven {
		// The guest can lack the commit only because it never got it. Then
		// it gets the commit now, and nothing is the agent's fault.
		fixes.regiven = true
		adopted, err := r.giveBackDelivered(ctx, sb, from)
		if err != nil {
			r.log.Warn("could not give the guest the delivered commit again", "commit", from, "error", err)
		}
		if adopted {
			return r.checkHistory(sb, fixes)
		}
	}
	if !ok {
		if fixes.history || r.tracker.OverBudget() {
			return "", fmt.Sprintf("Submit refused: the commit %s, which was delivered before, is not in the history of the agent's HEAD; "+
				"ask the agent to put it back with git, then submit again", shortSHA(from)), nil
		}
		fixes.history = true
		return rewrittenHistoryMessage(from), "", nil
	}
	violations, err := r.checkAgentCommits(ctx, from)
	if err != nil {
		return "", "", err
	}
	if len(violations) > 0 {
		if fixes.commits || r.tracker.OverBudget() {
			return "", "Submit refused: kvarn does not accept these commits:\n" + describeViolations(violations), nil
		}
		fixes.commits = true
		return violationsMessage(violations), "", nil
	}
	return "", "", nil
}

// checkDeliveredTree makes sure that the commit a submit pushes holds the
// work that passed the submit's checks: its tree must be validatedTree. A
// difference means that something changed the work after the checks, and
// that work must not reach the forge unchecked.
func checkDeliveredTree(ctx context.Context, repoDir, commit, validatedTree string) error {
	tree, err := gitscm.TreeOf(ctx, repoDir, commit)
	if err != nil {
		return fmt.Errorf("read the commit to deliver: %w", err)
	}
	if tree != validatedTree {
		return fmt.Errorf("the commit to deliver (%s) does not hold the work that passed validation (tree %s, want %s); submit again",
			shortSHA(commit), shortSHA(tree), shortSHA(validatedTree))
	}
	return nil
}

// currentCheckpoint returns the newest checkpoint commit.
func (r *interactiveRun) currentCheckpoint() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkpoint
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
// shape the delivery path reads from a sandbox. The delivery commits the tree
// of the newer commit from objects, so there is nothing to extract.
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
	var outcome session.SubmitOutcome
	switch res {
	case attemptDelivered:
		outcome = session.SubmitDelivered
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
		// The user asked for the revision of the pull request text, so the
		// result says what came of it.
		if plan.Revise != nil && plan.Revise.ByRequest && plan.Progress.Note != "" {
			msg += ". " + plan.Progress.Note
		}
	case attemptCancelled:
		outcome = session.SubmitCancelled
		msg = "Delivery cancelled"
	default:
		outcome = session.SubmitDeliveryFailed
		msg = "Delivery failed: " + describeDeliveryError(deliverErr)
		if plan.Push != nil && plan.Progress.Pushed {
			msg += recoverPushedDelivery(ctx, plan)
		}
	}
	s.emitSubmitResult(deliveryResult(plan, outcome, msg))
	var delivered *deliveredWork
	if res == attemptDelivered {
		delivered = &deliveredWork{
			requestsThrough: plan.RequestsThrough,
			worklogEntries:  plan.WorklogEntries,
			runToken:        plan.RunToken,
		}
		if plan.PullRequest != nil && plan.Progress.PRRef != "" && plan.Push != nil {
			delivered.headBranch = plan.Push.Branch
		}
	}
	s.noteInteractive(plan.SessionID, msg, delivered)
}

// deliveryResult is the SubmitResult of an interactive delivery, with what
// its progress says about the forge: the commit once it is pushed, and the
// pull request once the commit is on it.
func deliveryResult(plan *deliveryPlan, outcome session.SubmitOutcome, msg string) session.SubmitResultEvent {
	ev := session.SubmitResultEvent{
		SessionID: plan.SessionID,
		SubmitID:  plan.SubmitID,
		Outcome:   outcome,
		Message:   msg,
	}
	p := plan.Progress
	ev.PullRequestCreated = plan.PullRequest != nil && p.PRRef != ""
	if plan.Push != nil && p.Pushed {
		ev.Branch, ev.Commit = plan.Push.Branch, plan.Push.Commit
	}
	switch {
	case p.PRURL != "":
		ev.PullRequestURL = p.PRURL
	case plan.Push != nil && plan.Push.PRURL != "" && p.Pushed:
		// A follow-up commit names its pull request from the start, so the
		// URL counts only once the commit is on it.
		ev.PullRequestURL = plan.Push.PRURL
	}
	return ev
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

// submitResultToUpdate converts a SubmitResultEvent into its wire form.
func submitResultToUpdate(e session.SubmitResultEvent) *v1.SessionUpdate {
	res := &v1.SubmitResult{
		SubmitId:           e.SubmitID,
		Outcome:            submitOutcomeToProto(e.Outcome),
		Final:              e.Outcome.Final(),
		Message:            e.Message,
		PullRequestUrl:     e.PullRequestURL,
		PullRequestCreated: e.PullRequestCreated,
		Branch:             e.Branch,
		Commit:             e.Commit,
		Attempts:           int32(e.Attempts),
	}
	if !e.NextAttemptAt.IsZero() {
		res.NextAttemptAt = timestamppb.New(e.NextAttemptAt)
	}
	if !e.Deadline.IsZero() {
		res.RetryDeadline = timestamppb.New(e.Deadline)
	}
	return &v1.SessionUpdate{
		SessionId: e.SessionID,
		Event:     &v1.SessionUpdate_SubmitResult{SubmitResult: res},
	}
}

func submitOutcomeToProto(o session.SubmitOutcome) v1.SubmitOutcome {
	switch o {
	case session.SubmitDelivered:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_DELIVERED
	case session.SubmitNothingNew:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_NOTHING_NEW
	case session.SubmitNothingDelivered:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_NOTHING_DELIVERED
	case session.SubmitRetryScheduled:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_RETRY_SCHEDULED
	case session.SubmitStopped:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_STOPPED
	case session.SubmitFailed:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_FAILED
	case session.SubmitDeliveryFailed:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_DELIVERY_FAILED
	case session.SubmitCancelled:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_CANCELLED
	case session.SubmitInterrupted:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_INTERRUPTED
	default:
		return v1.SubmitOutcome_SUBMIT_OUTCOME_UNSPECIFIED
	}
}
