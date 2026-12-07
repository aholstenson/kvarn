package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
)

// SnapshotCommitOpts configures recording the worktree as an ordinary commit.
type SnapshotCommitOpts struct {
	RepoDir     string
	Message     string
	AuthorName  string
	AuthorEmail string
}

// SnapshotCommit records the whole worktree as a commit on top of HEAD and
// moves HEAD onto it. It is the single-parent form of MergeCommit: the
// worktree holds files extracted from a VM, and the commit only writes them
// down, so the index and the worktree are not touched by anything but the
// staging.
//
// A worktree that does not differ from HEAD records nothing. SnapshotCommit
// then returns HEAD and false, because a commit that changes nothing only
// makes the history longer.
func SnapshotCommit(ctx context.Context, opts SnapshotCommitOpts) (string, bool, error) {
	if opts.RepoDir == "" {
		return "", false, errors.New("repo dir is required")
	}
	if opts.Message == "" {
		return "", false, errors.New("commit message is required")
	}

	head, err := resolveCommit(ctx, opts.RepoDir, "HEAD")
	if err != nil {
		return "", false, fmt.Errorf("resolve HEAD: %w", err)
	}
	if _, err := Run(ctx, Cmd{Dir: opts.RepoDir, Sub: "add", Flags: []string{"-A"}}); err != nil {
		return "", false, fmt.Errorf("stage worktree: %w", err)
	}
	tree, err := Run(ctx, Cmd{Dir: opts.RepoDir, Sub: "write-tree"})
	if err != nil {
		return "", false, fmt.Errorf("write tree: %w", err)
	}
	treeOID := strings.TrimSpace(tree)
	if !isObjectID(treeOID) {
		return "", false, fmt.Errorf("write-tree returned %q, want an object id", treeOID)
	}
	headTree, err := Run(ctx, Cmd{
		Dir:      opts.RepoDir,
		Sub:      "rev-parse",
		Flags:    []string{"--verify", "--quiet"},
		Operands: []string{head + "^{tree}"},
	})
	if err != nil {
		return "", false, fmt.Errorf("resolve tree of HEAD: %w", err)
	}
	if strings.TrimSpace(headTree) == treeOID {
		return head, false, nil
	}

	out, err := Run(ctx, Cmd{
		Dir: opts.RepoDir,
		Config: []string{
			"user.name=" + opts.AuthorName,
			"user.email=" + opts.AuthorEmail,
			"commit.gpgsign=false",
		},
		Sub:   "commit-tree",
		Flags: []string{treeOID, "-p", head, "-F", "-"},
		Stdin: opts.Message,
	})
	if err != nil {
		return "", false, fmt.Errorf("create commit: %w", err)
	}
	sha := strings.TrimSpace(out)
	if !isObjectID(sha) {
		return "", false, fmt.Errorf("commit-tree returned %q, want an object id", sha)
	}
	if _, err := Run(ctx, Cmd{
		Dir:      opts.RepoDir,
		Sub:      "update-ref",
		Operands: []string{"HEAD", sha},
	}); err != nil {
		return "", false, fmt.Errorf("move HEAD onto the new commit: %w", err)
	}
	return sha, true, nil
}

// ResetWorktree makes the index and the worktree hold exactly the tree of rev,
// without moving HEAD. Files that the index tracks and rev does not have are
// removed.
//
// It is what lets a flat diff be applied more than once: a diff measured from
// rev only lists the paths that differ from rev, so it is complete only when
// it is applied to rev itself. Applied to a later commit, a path that went
// back to how rev had it would keep its later content.
func ResetWorktree(ctx context.Context, repoDir, rev string) error {
	oid, err := resolveCommit(ctx, repoDir, rev)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", rev, err)
	}
	if _, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "read-tree",
		Flags: []string{"--reset", "-u", oid},
	}); err != nil {
		return fmt.Errorf("reset worktree to %s: %w", oid, err)
	}
	return nil
}

// DetachHead points HEAD directly at rev without touching the index or the
// worktree, so the next commit has rev as its parent.
func DetachHead(ctx context.Context, repoDir, rev string) error {
	oid, err := resolveCommit(ctx, repoDir, rev)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", rev, err)
	}
	if _, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "update-ref",
		Flags:    []string{"--no-deref"},
		Operands: []string{"HEAD", oid},
	}); err != nil {
		return fmt.Errorf("detach HEAD at %s: %w", oid, err)
	}
	return nil
}

// CopyRepo makes dest a copy of the local repository src with no files
// checked out. The copy has every ref of src and every commit those refs
// reach, and it does not depend on src afterwards: src can be deleted while
// the copy is still in use. The copy has no remote, for the reason
// SanitizeClone gives.
//
// The objects are hard-linked where the filesystem allows it, so a copy costs
// little. A shallow src is the exception: git then ignores --local and
// transfers a pack, which carries only the commits that the branches reach.
// The fetch after the clone brings the other refs and their commits, such as
// a commit recorded only under refs/kvarn/. For a src that is not shallow the
// objects are already there, and the fetch only writes the refs.
func CopyRepo(ctx context.Context, src, dest string) error {
	if _, err := Run(ctx, Cmd{
		Sub:      "clone",
		Flags:    []string{"--local", "--no-checkout", "--quiet"},
		Operands: []string{src, dest},
	}); err != nil {
		return fmt.Errorf("copy repository: %w", err)
	}
	// --update-head-ok because the clone has the branch HEAD names, and the
	// refspec writes it again with the same commit. --update-shallow because
	// a ref of a shallow src can reach a shallow boundary the branches do not.
	if _, err := Run(ctx, Cmd{
		Dir:      dest,
		Sub:      "fetch",
		Flags:    []string{"--no-tags", "--quiet", "--update-head-ok", "--update-shallow"},
		Operands: []string{src, "+refs/*:refs/*"},
	}); err != nil {
		return fmt.Errorf("copy the refs of the repository: %w", err)
	}
	return SanitizeClone(ctx, dest)
}

// FetchRef copies ref from the local repository src into repoDir as dest,
// replacing what dest pointed at before.
func FetchRef(ctx context.Context, repoDir, src, ref, dest string) error {
	if _, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "fetch",
		Flags:    []string{"--no-tags", "--quiet"},
		Operands: []string{src, "+" + ref + ":" + dest},
	}); err != nil {
		return fmt.Errorf("fetch %s: %w", ref, err)
	}
	return nil
}

// ChangedPaths returns the paths that differ between two commits.
func ChangedPaths(ctx context.Context, repoDir, from, to string) ([]string, error) {
	fromOID, toOID, err := resolvePair(ctx, repoDir, from, to)
	if err != nil {
		return nil, err
	}
	return changedPaths(ctx, repoDir, fromOID, toOID)
}

// DiffCommits returns the unified diff from one commit to another, and the
// paths that differ between them.
func DiffCommits(ctx context.Context, repoDir, from, to string) (string, []string, error) {
	fromOID, toOID, err := resolvePair(ctx, repoDir, from, to)
	if err != nil {
		return "", nil, err
	}
	paths, err := changedPaths(ctx, repoDir, fromOID, toOID)
	if err != nil {
		return "", nil, err
	}
	diff, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "diff",
		Flags: []string{"--no-color", "--no-ext-diff", "--binary", fromOID, toOID},
	})
	if err != nil {
		return "", nil, fmt.Errorf("diff: %w", err)
	}
	return diff, paths, nil
}

// DiffCommitsLimited is DiffCommits with the diff cut at maxBytes. git stops
// once the limit is reached, so a large diff is never held in memory whole.
// truncated reports whether the diff was cut. The paths are always complete.
func DiffCommitsLimited(ctx context.Context, repoDir, from, to string, maxBytes int) (diff string, truncated bool, paths []string, err error) {
	fromOID, toOID, err := resolvePair(ctx, repoDir, from, to)
	if err != nil {
		return "", false, nil, err
	}
	paths, err = changedPaths(ctx, repoDir, fromOID, toOID)
	if err != nil {
		return "", false, nil, err
	}
	out := &cappedBuffer{max: max(maxBytes, 0)}
	_, err = Run(ctx, Cmd{
		Dir:    repoDir,
		Sub:    "diff",
		Flags:  []string{"--no-color", "--no-ext-diff", "--binary", fromOID, toOID},
		Stdout: out,
	})
	// A full buffer stops git on purpose, so the error that follows is the
	// cut and not a failure.
	if err != nil && !out.full {
		return "", false, nil, fmt.Errorf("diff: %w", err)
	}
	return out.buf.String(), out.full, paths, nil
}

// errOutputLimit stops a command whose output reached its cap.
var errOutputLimit = errors.New("output limit reached")

// cappedBuffer keeps the first max bytes written to it and refuses the rest.
type cappedBuffer struct {
	buf  bytes.Buffer
	max  int
	full bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	room := c.max - c.buf.Len()
	if len(p) > room {
		c.buf.Write(p[:room])
		c.full = true
		return room, errOutputLimit
	}
	return c.buf.Write(p)
}

// SetRef points ref at the commit rev names.
func SetRef(ctx context.Context, repoDir, ref, rev string) error {
	oid, err := resolveCommit(ctx, repoDir, rev)
	if err != nil {
		return fmt.Errorf("resolve %q: %w", rev, err)
	}
	if _, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "update-ref",
		Operands: []string{ref, oid},
	}); err != nil {
		return fmt.Errorf("set %s: %w", ref, err)
	}
	return nil
}

func resolvePair(ctx context.Context, repoDir, from, to string) (string, string, error) {
	fromOID, err := resolveCommit(ctx, repoDir, from)
	if err != nil {
		return "", "", fmt.Errorf("resolve %q: %w", from, err)
	}
	toOID, err := resolveCommit(ctx, repoDir, to)
	if err != nil {
		return "", "", fmt.Errorf("resolve %q: %w", to, err)
	}
	return fromOID, toOID, nil
}

// changedPaths lists the paths that differ between two object ids that
// resolveCommit has checked.
func changedPaths(ctx context.Context, repoDir, fromOID, toOID string) ([]string, error) {
	names, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "diff",
		Flags: []string{"--name-only", "-z", "--no-renames", fromOID, toOID},
	})
	if err != nil {
		return nil, fmt.Errorf("list changed paths: %w", err)
	}
	var paths []string
	for _, p := range strings.Split(names, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}
