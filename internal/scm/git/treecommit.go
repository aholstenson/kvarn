package git

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// TreeCommitOpts is one commit that CommitTree makes.
type TreeCommitOpts struct {
	RepoDir string
	// Branch is the branch that points at the result, and that HEAD names
	// after the call.
	Branch string
	// Tree is the tree of the new commit: a tree, or a commit whose tree it
	// takes.
	Tree        string
	Message     string
	AuthorName  string
	AuthorEmail string
}

// CommitTree records opts.Tree exactly as a commit on top of HEAD, points
// opts.Branch at it and moves HEAD onto that branch. When HEAD already has
// that tree, nothing is committed and the branch points at HEAD. It returns
// the commit the branch points at.
//
// The commit is made with commit-tree from objects only. No worktree or index
// is read, so no .gitattributes filter, end-of-line conversion or .gitignore
// rule can change the content between the check of a tree and its delivery.
// This also keeps a filter command from the host's git config from ever
// running on content that a guest wrote. For the same reason the system git
// config is not read, and the identity comes from the environment, not from
// any config file.
func CommitTree(ctx context.Context, opts TreeCommitOpts) (string, error) {
	if opts.RepoDir == "" || opts.Branch == "" || opts.Tree == "" {
		return "", errors.New("repo dir, branch and tree are required")
	}
	if opts.Message == "" {
		return "", errors.New("commit message is required")
	}
	head, err := resolveCommit(ctx, opts.RepoDir, "HEAD")
	if err != nil {
		return "", fmt.Errorf("resolve HEAD: %w", err)
	}
	headTree, err := TreeOf(ctx, opts.RepoDir, head)
	if err != nil {
		return "", err
	}
	tree, err := Run(ctx, Cmd{
		Dir:      opts.RepoDir,
		Sub:      "rev-parse",
		Flags:    []string{"--verify", "--quiet"},
		Operands: []string{opts.Tree + "^{tree}"},
	})
	if err != nil {
		return "", fmt.Errorf("resolve the tree %q: %w", opts.Tree, err)
	}
	tree = strings.TrimSpace(tree)
	if !isObjectID(tree) {
		return "", fmt.Errorf("the tree of %q is %q, want an object id", opts.Tree, tree)
	}

	sha := head
	if tree != headTree {
		out, err := Run(ctx, Cmd{
			Dir: opts.RepoDir,
			Env: []string{
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_AUTHOR_NAME=" + opts.AuthorName,
				"GIT_AUTHOR_EMAIL=" + opts.AuthorEmail,
				"GIT_COMMITTER_NAME=" + opts.AuthorName,
				"GIT_COMMITTER_EMAIL=" + opts.AuthorEmail,
			},
			Sub: "commit-tree",
			// The message arrives on stdin, so a body of any length and
			// shape never has to survive argv.
			Flags:    []string{"--no-gpg-sign", "-p", head, "-F", "-"},
			Operands: []string{tree},
			Stdin:    opts.Message,
		})
		if err != nil {
			return "", fmt.Errorf("commit the tree %s: %w", tree, err)
		}
		sha = strings.TrimSpace(out)
		if !isObjectID(sha) {
			return "", fmt.Errorf("commit-tree gave %q, want an object id", sha)
		}
	}

	branchRef := "refs/heads/" + opts.Branch
	if _, err := Run(ctx, Cmd{
		Dir:      opts.RepoDir,
		Sub:      "update-ref",
		Operands: []string{branchRef, sha},
	}); err != nil {
		return "", fmt.Errorf("point %s at %s: %w", opts.Branch, sha, err)
	}
	if _, err := Run(ctx, Cmd{
		Dir:      opts.RepoDir,
		Sub:      "symbolic-ref",
		Operands: []string{"HEAD", branchRef},
	}); err != nil {
		return "", fmt.Errorf("update HEAD: %w", err)
	}
	return sha, nil
}
