package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
)

// batchWork is the host side of a batch run whose agent commits its own
// work: the run's clone, which takes the guest's commits, and what the last
// check of them found. The delivery pushes the commits that the last sync
// took (see readyCommits).
type batchWork struct {
	s        *Service
	sb       Sandbox
	cloneDir string
	// start is the commit the run started from. The agent's history must
	// contain it, because the delivery puts the agent's commits on top of
	// it: on a new branch from it, or on the pull request whose head it is.
	start  string
	policy gitscm.CommitPolicy
	log    *slog.Logger

	// head and checkpoint are the guest's work as the last sync took it:
	// the guest's HEAD, and the commit whose tree is the whole workspace.
	head, checkpoint string
	// validatedTree is the tree of checkpoint. The commit that the delivery
	// pushes must have exactly this tree.
	validatedTree string
	// operation is the git operation that the last sync found in progress.
	operation unfinishedOperation
	fixes     historyFixes
	// markersFixed records that the agent had its fix for conflict markers.
	markersFixed bool
}

// knownCommits are the commits that the host knows the guest can have. An
// export leaves out every commit that they reach.
func (w *batchWork) knownCommits(ctx context.Context) []string {
	return uniqueCommits(append([]string{w.head, w.start}, originTipsIn(ctx, w.cloneDir, w.log)...))
}

// sync takes the guest's commits and uncommitted changes into the clone. It
// runs after the validation, so the workspace it takes is the one that
// passed.
func (w *batchWork) sync(ctx context.Context) error {
	snap, err := w.s.syncGuestWork(ctx, w.sb, w.cloneDir, w.knownCommits)
	if err != nil {
		return fmt.Errorf("take the agent's work to the host: %w", err)
	}
	checkpoint := snap.WIP
	if checkpoint == "" {
		checkpoint = snap.Head
	}
	tree, err := gitscm.TreeOf(ctx, w.cloneDir, checkpoint)
	if err != nil {
		return err
	}
	w.head, w.checkpoint, w.validatedTree = snap.Head, checkpoint, tree
	w.operation = operationOf(snap)
	return nil
}

// check checks the work that the last sync took: no git operation such as
// a merge may be in progress, the history must contain the commit the run
// started from, its new commits must pass the commit checks, and the
// changes that the agent did not commit must hold no conflict markers,
// which an unfinished merge leaves. It runs no agent itself. It returns the
// message of a fix for the agent when the agent can still fix a problem
// (one for each kind of problem, and only when canFix), the reason for the
// refusal when a problem remains, or neither when the work can be
// delivered.
//
// The operation comes first: while one is in progress, the history and the
// uncommitted changes are only part of what the agent is doing.
func (w *batchWork) check(ctx context.Context, canFix bool) (fix, refusal string, err error) {
	if w.operation.inProgress() {
		what := w.operation.describe(ctx, w.cloneDir, w.log)
		if w.fixes.unfinished || !canFix {
			return "", "in the agent's workspace " + what + ", so nothing was delivered", nil
		}
		w.fixes.unfinished = true
		return batchUnfinishedMessage(what, w.operation), "", nil
	}
	wip := ""
	if w.checkpoint != w.head {
		wip = w.checkpoint
	}
	ok, violations, err := checkGuestHistory(ctx, w.cloneDir, w.start, w.head, wip, originTipsIn(ctx, w.cloneDir, w.log), w.policy)
	if err != nil {
		return "", "", err
	}
	if !ok {
		if w.fixes.history || !canFix {
			return "", fmt.Sprintf("the agent's history does not contain %s, the commit the run started from; nothing was delivered",
				shortSHA(w.start)), nil
		}
		w.fixes.history = true
		return batchRewrittenHistoryMessage(w.start), "", nil
	}
	if len(violations) > 0 {
		if w.fixes.commits || !canFix {
			return "", "kvarn does not accept these commits, so nothing was delivered:\n" + describeViolations(violations), nil
		}
		w.fixes.commits = true
		return batchViolationsMessage(violations), "", nil
	}
	if wip != "" {
		files, err := gitscm.ConflictMarkerFiles(ctx, w.cloneDir, w.head, wip)
		if err != nil {
			return "", "", err
		}
		if len(files) > 0 {
			if w.markersFixed || !canFix {
				return "", "these files hold conflict markers that are not committed, so nothing was delivered: " + strings.Join(files, ", "), nil
			}
			w.markersFixed = true
			return batchConflictMarkersMessage(files), "", nil
		}
	}
	return "", "", nil
}

// ready is the work that the last sync took, for the delivery.
func (w *batchWork) ready() readyCommits {
	return readyCommits{from: w.start, head: w.head, checkpoint: w.checkpoint}
}

// batchRewrittenHistoryMessage asks the agent of a batch run to put back
// the commit the run started from.
func batchRewrittenHistoryMessage(start string) string {
	return fmt.Sprintf("[Automatic message from kvarn. kvarn cannot deliver your work: the commit %s, where this run started, "+
		"is no longer in the history of HEAD. kvarn delivers your commits on top of that commit, so your history must contain it. "+
		"Put it back with git, for example with `git merge %s`, and keep your newer work. "+
		"Do not use force options, and do not amend, rebase or reset commits that are on origin. "+
		"Then reply with one short line about what you did.]", start, start)
}

// batchUnfinishedMessage asks the agent of a batch run to finish or stop a
// git operation that is in progress. what is the operation's description.
func batchUnfinishedMessage(what string, u unfinishedOperation) string {
	return "[Automatic message from kvarn. kvarn cannot deliver your work: in your workspace " + what + ". " +
		u.howToFinish() + " Then reply with one short line about what you did.]"
}

// batchConflictMarkersMessage asks the agent of a batch run to finish a
// merge that left conflict markers in its uncommitted changes.
func batchConflictMarkersMessage(files []string) string {
	return "[Automatic message from kvarn. kvarn cannot deliver your work: these files have changes that are not committed, " +
		"and they hold conflict markers: " + strings.Join(files, ", ") + ". " +
		"If a merge is not finished, resolve each conflict, remove the markers, run the build and the tests, " +
		"stage the files by name and commit the merge. " +
		"Then reply with one short line about what you did.]"
}

// batchViolationsMessage asks the agent of a batch run to fix commits that
// the host refuses.
func batchViolationsMessage(violations []gitscm.CommitViolation) string {
	return "[Automatic message from kvarn. kvarn cannot deliver your work: it refuses these commits:\n\n" +
		describeViolations(violations) +
		"\n\nFix them with git. Change only commits that are not on origin yet: the listed commits and the commits after them. " +
		"Commits that are on origin must not change. Do not change user.name or user.email. " +
		"Then reply with one short line about what you did.]"
}
