package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aholstenson/kvarn/internal/scm"
)

// RemoteBranchDeletion is what DeleteRemoteBranch found and did.
type RemoteBranchDeletion int

const (
	// RemoteBranchDeleted is a branch that pointed at the expected commit and
	// is now deleted.
	RemoteBranchDeleted RemoteBranchDeletion = iota
	// RemoteBranchGone is a branch that the remote does not have.
	RemoteBranchGone
	// RemoteBranchMoved is a branch that points at another commit than the
	// expected one. It is not deleted.
	RemoteBranchMoved
)

// DeleteRemoteBranchOpts names a branch to delete and the commit it must
// still point at.
type DeleteRemoteBranchOpts struct {
	RemoteURL   string
	Branch      string
	Commit      string
	Credentials scm.CredentialSource
}

// DeleteRemoteBranch deletes a branch on the remote, but only while it still
// points at opts.Commit. A branch that moved has commits that somebody else
// pushed, and deleting it would throw their work away.
//
// The branch is read first, so a branch that is gone or that moved is told
// apart from a deletion. The delete itself carries a lease on the same
// commit, so a push that lands between the read and the delete still keeps
// the branch.
//
// An error is a failure to reach the remote or a refusal from it. Use
// IsTransientPushError to tell whether a later attempt can succeed.
func DeleteRemoteBranch(ctx context.Context, opts DeleteRemoteBranchOpts) (RemoteBranchDeletion, error) {
	if opts.RemoteURL == "" {
		return 0, errors.New("remote URL is required")
	}
	if opts.Branch == "" {
		return 0, errors.New("branch is required")
	}
	if !isObjectID(opts.Commit) {
		return 0, fmt.Errorf("commit %q is not a full object id", opts.Commit)
	}
	ref := "refs/heads/" + opts.Branch

	auth, err := ResolveAuth(ctx, opts.RemoteURL, opts.Credentials)
	if err != nil {
		return 0, fmt.Errorf("configure auth: %w", err)
	}
	defer auth.Close()

	out, err := Run(ctx, Cmd{
		Config:   auth.Config,
		Env:      auth.Env,
		Sub:      "ls-remote",
		Flags:    []string{"--heads"},
		Operands: []string{opts.RemoteURL, ref},
	})
	if err != nil {
		return 0, fmt.Errorf("read branch %s: %w", opts.Branch, err)
	}
	current := ""
	for _, line := range strings.Split(out, "\n") {
		// The pattern also matches a ref that only ends in ref, so only an
		// exact name counts.
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == ref {
			current = fields[0]
		}
	}
	switch current {
	case "":
		return RemoteBranchGone, nil
	case opts.Commit:
	default:
		return RemoteBranchMoved, nil
	}

	// git refuses to push from outside a repository, also when the push only
	// deletes. An empty repository is enough, and it keeps the push away from
	// every clone that holds work.
	dir, err := os.MkdirTemp("", "kvarn-delete-*")
	if err != nil {
		return 0, fmt.Errorf("prepare delete: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if _, err := Run(ctx, Cmd{Sub: "init", Flags: []string{"-q", "--bare"}, Operands: []string{dir}}); err != nil {
		return 0, fmt.Errorf("prepare delete: %w", err)
	}

	// The lease names the branch inside the option's own argument. That is
	// safe, because git reads the whole argument as the option's value: it
	// cannot become a second option however the branch is spelled.
	_, err = Run(ctx, Cmd{
		Dir:      dir,
		Config:   auth.Config,
		Env:      auth.Env,
		Sub:      "push",
		Flags:    []string{"--force-with-lease=" + ref + ":" + opts.Commit},
		Operands: []string{opts.RemoteURL, ":" + ref},
	})
	switch {
	case err == nil:
		return RemoteBranchDeleted, nil
	case strings.Contains(err.Error(), "stale info"):
		// The lease failed: somebody pushed after the read.
		return RemoteBranchMoved, nil
	case strings.Contains(err.Error(), "remote ref does not exist"):
		return RemoteBranchGone, nil
	default:
		return 0, fmt.Errorf("delete branch %s: %w", opts.Branch, err)
	}
}
