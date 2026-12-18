package git

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// IsAncestor reports whether ancestor is reachable from descendant. A commit
// is its own ancestor.
func IsAncestor(ctx context.Context, repoDir, ancestor, descendant string) (bool, error) {
	_, err := Run(ctx, Cmd{
		Dir:      repoDir,
		Sub:      "merge-base",
		Flags:    []string{"--is-ancestor"},
		Operands: []string{ancestor, descendant},
	})
	if err == nil {
		return true, nil
	}
	// --is-ancestor exits 1 for "no" and 128 when it cannot read a revision.
	if isExitCode(err, 1) {
		return false, nil
	}
	return false, fmt.Errorf("merge-base --is-ancestor %s %s: %w", ancestor, descendant, err)
}

// RecentSubjects returns the subjects of the newest n non-merge commits on the
// first-parent line of ref, newest first. It returns fewer when the history is
// shorter. The subjects show the commit style of a repository.
func RecentSubjects(ctx context.Context, repoDir, ref string, n int) ([]string, error) {
	if n <= 0 {
		return nil, nil
	}
	oid, err := resolveCommit(ctx, repoDir, ref)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", ref, err)
	}
	out, err := Run(ctx, Cmd{
		Dir:    repoDir,
		Config: []string{"log.showSignature=false"},
		Sub:    "log",
		Flags: []string{
			"--first-parent", "--no-merges", "--no-color", "-z",
			"-n", strconv.Itoa(n), "--format=%s", oid,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("list recent commits: %w", err)
	}
	var subjects []string
	for _, s := range strings.Split(out, "\x00") {
		if s = strings.TrimPrefix(s, "\n"); s != "" {
			subjects = append(subjects, s)
		}
	}
	return subjects, nil
}
