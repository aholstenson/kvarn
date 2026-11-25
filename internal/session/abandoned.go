package session

import "time"

// AbandonedBranch is a branch that a delivery pushed to the forge and then
// left without a pull request, because the delivery failed for good or was
// cancelled after the push. The orchestrator deletes such a branch from the
// forge after a retention, if it is still safe to do so.
//
// The record does not belong to its session: the branch stays on the forge
// after the session is pruned, so pruning a session does not remove the
// record. That is also why the record holds the project, which is what the
// orchestrator resolves the forge from.
type AbandonedBranch struct {
	// Project is the project whose repository holds the branch.
	Project string
	// Branch is the branch name on the forge, without "refs/heads/".
	Branch string
	// SessionID is the session whose delivery pushed the branch.
	SessionID string
	// Commit is the commit the delivery pushed. The branch is deleted only
	// while it still points at this commit.
	Commit string
	// AbandonedAt is when the delivery left the branch.
	AbandonedAt time.Time
}
