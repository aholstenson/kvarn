package git

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/aholstenson/kvarn/internal/scm"
)

// UnshallowOpts configures completing a shallow repository's history.
type UnshallowOpts struct {
	RepoDir     string
	Source      string
	Credentials scm.CredentialSource
	// Refs are the refs whose history to complete, spelled as they exist in the
	// source (e.g. "refs/heads/main"). They are fetched without a destination
	// so that objects arrive without git having to write the branch the
	// repository currently has checked out, which it refuses to do.
	Refs []string
}

// Unshallow completes the history of a shallow clone from source.
//
// It is the escape hatch for a merge base that lies deeper than the clone's
// depth: without the commit where the two branches parted, git cannot compute
// what the merge should do, and a merge it computes anyway is wrong in a way
// nobody would notice until the diff was read. The cost is disk rather than
// network when the source is the host's own mirror.
//
// A repository that is not shallow is left alone: git rejects --unshallow there,
// and there is nothing to complete.
func Unshallow(ctx context.Context, opts UnshallowOpts) error {
	if opts.RepoDir == "" {
		return errors.New("repo dir is required")
	}
	if opts.Source == "" {
		return errors.New("source is required")
	}
	if len(opts.Refs) == 0 {
		return errors.New("at least one ref is required")
	}
	shallow, err := IsShallow(ctx, opts.RepoDir)
	if err != nil {
		return err
	}
	if !shallow {
		return nil
	}

	auth, err := ResolveAuth(ctx, opts.Source, opts.Credentials)
	if err != nil {
		return err
	}
	defer auth.Close()

	if _, err := Run(ctx, Cmd{
		Dir:      opts.RepoDir,
		Config:   auth.Config,
		Env:      auth.Env,
		Sub:      "fetch",
		Flags:    []string{"--unshallow", "--no-tags"},
		Operands: append([]string{opts.Source}, opts.Refs...),
	}); err != nil {
		return fmt.Errorf("unshallow: %w", err)
	}
	return nil
}

// IsShallow reports whether repoDir has a truncated history.
func IsShallow(ctx context.Context, repoDir string) (bool, error) {
	out, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "rev-parse",
		Flags: []string{"--is-shallow-repository"},
	})
	if err != nil {
		return false, fmt.Errorf("check shallowness: %w", err)
	}
	return strings.TrimSpace(out) == "true", nil
}

// HasMergeBase reports whether the two revisions share an ancestor the
// repository actually holds. A shallow clone can answer no to a pair that does
// share one upstream, which is exactly the case Unshallow exists for.
func HasMergeBase(ctx context.Context, repoDir, a, b string) (bool, error) {
	_, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "merge-base",
		Operands: []string{a, b},
	})
	if err == nil {
		return true, nil
	}
	// merge-base exits 1 when there is no common ancestor and 128 when it could
	// not read a ref. Only the second is a fault worth reporting; the first is
	// the answer.
	if isExitCode(err, 1) {
		return false, nil
	}
	return false, fmt.Errorf("merge-base %s %s: %w", a, b, err)
}

// OnlyMerges reports whether every commit on the first-parent line from from
// to to is a merge commit. It is false when there is no such commit. The
// commits that a merge brings in are not on that line, so they do not count.
//
// A delivery uses it to tell a run that only merged its base branch from a
// run that changed the work: a merge brings in changes that the pull request
// text does not describe, so they give no reason to revise that text.
func OnlyMerges(ctx context.Context, repoDir, from, to string) (bool, error) {
	fromOID, err := resolveCommit(ctx, repoDir, from)
	if err != nil {
		return false, fmt.Errorf("resolve %q: %w", from, err)
	}
	toOID, err := resolveCommit(ctx, repoDir, to)
	if err != nil {
		return false, fmt.Errorf("resolve %q: %w", to, err)
	}
	if fromOID == toOID {
		return false, nil
	}
	out, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "rev-list",
		Flags:    []string{"--first-parent", "--no-merges", "--max-count=1"},
		Operands: []string{toOID, "^" + fromOID},
	})
	if err != nil {
		return false, fmt.Errorf("list commits after %s: %w", fromOID, err)
	}
	return strings.TrimSpace(out) == "", nil
}

// conflictMarkerPattern matches the first and the last line of a conflict
// that git writes into a file it could not merge.
const conflictMarkerPattern = "^(<<<<<<<|>>>>>>>)( |$)"

// conflictGrepChunk is the largest number of paths one grep gets, because a
// command line has a size limit.
const conflictGrepChunk = 256

// ConflictMarkerFiles returns the paths that differ between from and to and
// that hold a conflict marker in to. A file in that list is the result of a
// merge that nobody finished, and delivering it would put the markers in the
// pull request. Only the changed paths are read, so a file that holds such a
// line on purpose and that the work did not touch does not count.
func ConflictMarkerFiles(ctx context.Context, repoDir, from, to string) ([]string, error) {
	toOID, err := resolveCommit(ctx, repoDir, to)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", to, err)
	}
	paths, err := ChangedPaths(ctx, repoDir, from, toOID)
	if err != nil {
		return nil, err
	}
	var found []string
	for len(paths) > 0 {
		chunk := paths[:min(conflictGrepChunk, len(paths))]
		paths = paths[len(chunk):]
		out, err := Run(ctx, Cmd{
			Dir: repoDir,
			// The paths are names, not patterns.
			Env:      []string{"GIT_LITERAL_PATHSPECS=1"},
			Sub:      "grep",
			Flags:    []string{"-l", "-z", "-I", "-E", "-e", conflictMarkerPattern},
			Operands: append([]string{toOID, "--"}, chunk...),
		})
		if err != nil {
			// grep exits 1 when nothing matches.
			if isExitCode(err, 1) {
				continue
			}
			return nil, fmt.Errorf("look for conflict markers: %w", err)
		}
		for _, entry := range strings.Split(out, "\x00") {
			if entry == "" {
				continue
			}
			found = append(found, strings.TrimPrefix(entry, toOID+":"))
		}
	}
	return found, nil
}

// ResolveRef returns the object id of the commit a revision names.
func ResolveRef(ctx context.Context, repoDir, rev string) (string, error) {
	return resolveCommit(ctx, repoDir, rev)
}

// resolveCommit turns a revision into the object id of the commit it names,
// which is both a validation and what lets the id be passed as an option
// afterwards.
func resolveCommit(ctx context.Context, repoDir, rev string) (string, error) {
	out, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "rev-parse",
		Flags:    []string{"--verify", "--quiet"},
		Operands: []string{rev + "^{commit}"},
	})
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(out)
	if !isObjectID(oid) {
		return "", fmt.Errorf("%q does not name a commit", rev)
	}
	return oid, nil
}

// objectIDRe matches a full object id in either hash format git supports.
var objectIDRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func isObjectID(s string) bool { return objectIDRe.MatchString(s) }

// isExitCode reports whether err came from a command that exited with code.
func isExitCode(err error, code int) bool {
	var ee interface{ ExitCode() int }
	return errors.As(err, &ee) && ee.ExitCode() == code
}
