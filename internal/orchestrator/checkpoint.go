package orchestrator

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/aholstenson/kvarn/internal/agent"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
)

// runCheckpointer turns a boundary the agent reaches mid-run into a commit in
// the job clone.
//
// It is the host half of the merge: the guest resolves the merge and says so,
// and this extracts the tree at that moment and records it with the two parents
// the merge actually had. Nothing is pushed — the clone stays local until
// delivery, so the property that nothing leaves the host mid-run is preserved,
// and a run that fails after a merge leaves the pull request untouched.
//
// An interactive session uses the same seam for the end of each turn, with an
// empty MergeParent: the workspace becomes an ordinary commit on top of the
// previous one, so the host clone always holds the work so far.
type runCheckpointer struct {
	sess        Sandbox
	cloneDir    string
	authorName  string
	authorEmail string
	log         *slog.Logger

	mu    sync.Mutex
	count int
	// extractBase is the commit in the clone whose tree is the guest's base
	// commit: the clone's starting commit, and after a merge the merge commit.
	// Extraction is a flat diff from the guest's base, so a turn checkpoint
	// first puts the clone's worktree back to this tree. Empty until the first
	// turn checkpoint reads it from HEAD.
	extractBase string
}

// Checkpoint satisfies agent.Checkpointer.
func (c *runCheckpointer) Checkpoint(ctx context.Context, req agent.CheckpointRequest) error {
	switch req.Kind {
	case agent.CheckpointMerge:
		return c.checkpointMerge(ctx, req)
	case agent.CheckpointTurn:
		_, _, err := c.checkpointTurn(ctx, req.Message)
		return err
	default:
		return fmt.Errorf("unsupported checkpoint kind %d", req.Kind)
	}
}

func (c *runCheckpointer) checkpointMerge(ctx context.Context, req agent.CheckpointRequest) error {
	if req.MergeParent == "" {
		return fmt.Errorf("a merge checkpoint needs the commit that was merged")
	}
	if req.GuestCommit == "" {
		return fmt.Errorf("a merge checkpoint needs the commit the guest recorded")
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.sess.ExtractChanges(ctx, c.cloneDir); err != nil {
		return fmt.Errorf("extract the merge result from the VM: %w", err)
	}

	sha, err := gitscm.MergeCommit(ctx, gitscm.MergeCommitOpts{
		RepoDir:     c.cloneDir,
		Message:     req.Message,
		MergeParent: req.MergeParent,
		AuthorName:  c.authorName,
		AuthorEmail: c.authorEmail,
	})
	if err != nil {
		return fmt.Errorf("record the merge commit: %w", err)
	}

	// Every later extraction now measures against the commit the guest made, so
	// the trailing commit carries what the agent did after the merge and not the
	// merge all over again.
	c.sess.SetBaseCommit(req.GuestCommit)
	c.extractBase = sha

	c.count++
	c.log.Info("recorded a merge commit",
		"sha", sha, "merge_parent", req.MergeParent, "guest_commit", req.GuestCommit)
	return nil
}

// checkpointTurn records the workspace as a commit on top of the clone's HEAD
// and returns that commit. It reports false and returns HEAD when the
// workspace is the same as at the last checkpoint.
//
// The guest's base does not move, because the guest records no commit of its
// own. So the clone's worktree is first reset to the tree the guest's base
// has: the diff that comes out of the VM is then complete, including a file
// that a later turn changed back.
func (c *runCheckpointer) checkpointTurn(ctx context.Context, message string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.extractBase == "" {
		head, err := gitscm.ResolveRef(ctx, c.cloneDir, "HEAD")
		if err != nil {
			return "", false, fmt.Errorf("resolve the clone's starting commit: %w", err)
		}
		c.extractBase = head
	}
	if err := gitscm.ResetWorktree(ctx, c.cloneDir, c.extractBase); err != nil {
		return "", false, err
	}
	if err := c.sess.ExtractChanges(ctx, c.cloneDir); err != nil {
		return "", false, fmt.Errorf("extract the workspace from the VM: %w", err)
	}
	sha, created, err := gitscm.SnapshotCommit(ctx, gitscm.SnapshotCommitOpts{
		RepoDir:     c.cloneDir,
		Message:     message,
		AuthorName:  c.authorName,
		AuthorEmail: c.authorEmail,
	})
	if err != nil {
		return "", false, fmt.Errorf("record the checkpoint commit: %w", err)
	}
	if created {
		c.count++
	}
	return sha, created, nil
}

// Count is how many commits the run has already recorded. Delivery reads it:
// with no changed files left but a commit already made, there is still
// something to push.
//
// Nil-safe, because most runs have no checkpointer at all and every caller
// would otherwise have to say so.
func (c *runCheckpointer) Count() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}
