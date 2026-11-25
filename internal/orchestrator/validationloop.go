package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/agent/cost"
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/session"
)

// validationLoop runs a mode's validation and gives each failure back to the
// agent to fix, until the required steps pass or the retries are used up. A
// one-shot job runs it once, around its whole agent run. An interactive
// session runs it on each submit, around the work already in the workspace.
type validationLoop struct {
	sessionID string
	mode      *coding.Mode
	sandbox   Sandbox
	// cfg is the project's configuration with the steps the request added.
	cfg        *projconfig.Config
	judge      sandbox.PromptJudge
	maxRetries int
	// gateOnDiff says whether path-scoped steps are gated on the run's diff.
	// It is asked on every pass, because a merge during a fix can change the
	// answer.
	gateOnDiff func() bool
	// fix runs the agent once: on attempt 0 with an empty followup, after a
	// failure with the retry prompt. Nil when the run has no agent. An error
	// stops the loop and comes back unchanged.
	fix func(ctx context.Context, attempt int, followup string) error
	// skipFirstFix leaves out attempt 0's agent run, for work that is already
	// done when validation starts.
	skipFirstFix bool
	tracker      *cost.Tracker
	log          *slog.Logger
}

// validationOutcome is how a validation loop ended without an error.
type validationOutcome struct {
	// result is the last validation pass, or nil when no validation ran.
	result *sandbox.ValidationResult
	// requiredFailed records a verdict the run has to deliver before it
	// reports it. Under `require` a red required step ends the run, but ending
	// it at once would skip the delivery that is the entire output of a mode
	// written to say whether someone else's branch passes.
	requiredFailed bool
}

// errValidationExhausted is wrapped by the error a validation loop returns
// when the required steps still fail after every retry it was allowed.
var errValidationExhausted = errors.New("required validation steps failed")

// validationRunError is a failure of the validation machinery itself — the
// changed files could not be listed or the steps could not run — rather than
// a step that failed.
type validationRunError struct{ err error }

func (e *validationRunError) Error() string { return e.err.Error() }
func (e *validationRunError) Unwrap() error { return e.err }

// validates reports whether the loop has steps to run at all. Whether the
// project's checks run is the mode's decision, not a consequence of it writing
// files: a read-only mode may exist precisely to run them against someone
// else's branch and report an honest verdict.
func (l *validationLoop) validates() bool {
	return l.mode.Validation != coding.ValidationSkip && l.cfg != nil &&
		(len(l.cfg.Validation.Required) > 0 || len(l.cfg.Validation.Advisory) > 0)
}

// run drives the loop. Its error is one of: what fix returned, a
// *validationRunError, or an error that wraps errValidationExhausted (with
// cost.ErrBudgetExceeded too when the budget ran out first).
func (l *validationLoop) run(ctx context.Context, s *Service) (validationOutcome, error) {
	var out validationOutcome
	validates := l.validates()
	for attempt := 0; ; attempt++ {
		followup := ""
		if attempt > 0 {
			followup = agent.BuildRetryPrompt(out.result, attempt, l.maxRetries)
			s.sessionMgr.UpdateState(ctx, l.sessionID, session.StateRunning,
				fmt.Sprintf("Retrying after validation failure (attempt %d/%d)",
					attempt, l.maxRetries))
		}

		if l.fix != nil && (attempt > 0 || !l.skipFirstFix) {
			if err := l.fix(ctx, attempt, followup); err != nil {
				return out, err
			}
		}

		if !validates {
			return out, nil
		}

		l.log.Info("running validation steps", "attempt", attempt+1)
		s.sessionMgr.UpdateState(ctx, l.sessionID, session.StateValidating, "Running validation")

		// Path-scoped steps are gated on the run's own diff, which only a mode
		// that writes one has. A read-only run leaves the list nil so every step
		// runs: gating it on an empty diff would skip each step that declares
		// `paths:` and report the pass those skips add up to.
		//
		// A run that has merged leaves it nil for a related reason: the diff now
		// describes only what came after the merge, so gating on it would skip
		// exactly the steps a merge most needs run.
		var changedFiles []string
		if l.gateOnDiff != nil && l.gateOnDiff() {
			var err error
			changedFiles, err = l.sandbox.ChangedFiles(ctx)
			if err != nil {
				l.log.Error("failed to get changed files", "error", err)
				return out, &validationRunError{fmt.Errorf("changed files: %w", err)}
			}
		}

		onStepDone := s.makeStepCallback(ctx, l.sessionID)
		onOutput := s.makeOutputCallback(ctx, l.sessionID)
		result, err := l.sandbox.RunValidation(ctx, l.cfg, changedFiles, l.judge, onStepDone, onOutput)
		if err != nil {
			l.log.Error("validation failed", "error", err)
			return out, &validationRunError{fmt.Errorf("validation: %w", err)}
		}
		out.result = result

		if result.RequiredPassed {
			l.log.Info("validation complete", "attempt", attempt+1)
			return out, nil
		}

		// `require` is a verdict, not a repair loop: it settles on the first red
		// required step, which is what lets a read-only mode report that someone
		// else's branch does not build. The run is already lost, so it breaks
		// out to deliver the verdict and fails once that has gone out.
		if l.mode.Validation == coding.ValidationRequire {
			l.log.Error("required validation steps failed")
			out.requiredFailed = true
			return out, nil
		}
		// A read-only run has nothing to fix and nothing to break, so under
		// `run` a red step is reported and the run continues to deliver
		// whatever the agent produced. A mode that wants the failure to count
		// asks for `require`.
		if l.mode.ReadOnly() {
			l.log.Warn("required validation steps failed in a read-only run; reporting without failing the job")
			return out, nil
		}

		if l.fix == nil || attempt >= l.maxRetries {
			l.log.Error("required validation steps failed", "attempts", attempt+1)
			return out, fmt.Errorf("%w after %d attempts", errValidationExhausted, attempt+1)
		}
		if l.tracker != nil && l.tracker.OverBudget() {
			l.log.Error("required validation failed; cost budget exhausted")
			return out, fmt.Errorf("%w; cost budget exhausted: %w", errValidationExhausted, cost.ErrBudgetExceeded)
		}
	}
}

// agentRunError is an agent run that failed inside a validation loop.
type agentRunError struct{ err error }

func (e *agentRunError) Error() string { return e.err.Error() }
func (e *agentRunError) Unwrap() error { return e.err }
