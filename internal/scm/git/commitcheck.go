package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// CommitIdentity is the name and email of a commit author or committer.
type CommitIdentity struct{ Name, Email string }

func (i CommitIdentity) String() string { return i.Name + " <" + i.Email + ">" }

// CommitPolicy is what the host accepts in commits that a guest made.
type CommitPolicy struct {
	// Identity is the only author and committer allowed, unless
	// AllowOtherIdentities is set.
	Identity CommitIdentity
	// AllowSubmoduleChanges accepts commits that add, remove or move a
	// gitlink (a submodule entry, mode 160000).
	AllowSubmoduleChanges bool
	// AllowOtherIdentities accepts any author and committer.
	AllowOtherIdentities bool
}

// CommitViolation is one reason why the host refuses a commit.
type CommitViolation struct{ Commit, Subject, Reason string }

const (
	gitlinkMode = "160000"
	nullMode    = "000000"
	// maxLFSPointerSize is the largest size of a Git LFS pointer file. The
	// LFS specification keeps pointers below 1024 bytes, so a larger blob
	// is never read.
	maxLFSPointerSize = 1024
)

// lfsPointerPrefixes are the first bytes of a Git LFS pointer file. The
// second one is the spec URL of early LFS versions, which LFS still reads.
var lfsPointerPrefixes = [][]byte{
	[]byte("version https://git-lfs.github.com/spec/v1"),
	[]byte("version https://hawser.github.com/spec/v1"),
}

// CheckCommits checks every commit reachable from head and not from any of
// exclude against p, and returns the violations, oldest commit first. A nil
// result means that every commit passed.
//
// The checks:
//   - Identity: the author and the committer must equal p.Identity, unless
//     p.AllowOtherIdentities.
//   - Gitlinks: a commit must not add, remove or move a gitlink, unless
//     p.AllowSubmoduleChanges.
//   - LFS: a commit must not add or change a blob that is a Git LFS pointer.
//     The LFS objects of such a pointer exist only in the guest, so they
//     would never reach the LFS server.
//
// A commit with one parent is compared with that parent. A merge is compared
// with the combined diff, which lists only the paths whose result differs
// from every parent. Thus a merge that brings in a gitlink move from its other
// parent is not a violation, but a merge whose result is a new value is.
func CheckCommits(ctx context.Context, repoDir, head string, exclude []string, p CommitPolicy) ([]CommitViolation, error) {
	if !p.AllowOtherIdentities && (p.Identity.Name == "" || p.Identity.Email == "") {
		return nil, errors.New("commit identity is required when other identities are not allowed")
	}
	commits, err := listCommits(ctx, repoDir, head, exclude)
	if err != nil {
		return nil, err
	}

	var (
		perCommit  = make([][]CommitViolation, len(commits))
		candidates []lfsCandidate
	)
	for i, c := range commits {
		v := func(reason string) {
			perCommit[i] = append(perCommit[i], CommitViolation{Commit: c.oid, Subject: c.subject, Reason: reason})
		}
		if !p.AllowOtherIdentities {
			if c.author != p.Identity {
				v(fmt.Sprintf("the author is %q, not %q", c.author.String(), p.Identity.String()))
			}
			if c.committer != p.Identity {
				v(fmt.Sprintf("the committer is %q, not %q", c.committer.String(), p.Identity.String()))
			}
		}

		entries, err := commitChanges(ctx, repoDir, c)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !p.AllowSubmoduleChanges {
				if reason := gitlinkChange(e); reason != "" {
					v(reason)
				}
			}
			if e.resultMode == "100644" || e.resultMode == "100755" {
				candidates = append(candidates, lfsCandidate{commit: i, blob: e.resultOID, path: e.path})
			}
		}
	}

	pointers, err := lfsPointers(ctx, repoDir, candidates)
	if err != nil {
		return nil, err
	}
	for _, cand := range candidates {
		if pointers[cand.blob] {
			c := commits[cand.commit]
			perCommit[cand.commit] = append(perCommit[cand.commit], CommitViolation{
				Commit:  c.oid,
				Subject: c.subject,
				Reason:  fmt.Sprintf("%q is a Git LFS pointer; Git LFS is not supported", cand.path),
			})
		}
	}

	var out []CommitViolation
	for _, vs := range perCommit {
		out = append(out, vs...)
	}
	return out, nil
}

type commitInfo struct {
	oid       string
	parents   []string
	author    CommitIdentity
	committer CommitIdentity
	subject   string
}

// listCommits returns the commits in head and not in exclude, oldest first.
func listCommits(ctx context.Context, repoDir, head string, exclude []string) ([]commitInfo, error) {
	headOID, err := resolveCommit(ctx, repoDir, head)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", head, err)
	}
	// Every revision is resolved to an object id first, so that it can go in
	// Flags: a "^" in front of an operand after --end-of-options is a ref
	// name, not an exclusion.
	flags := []string{
		"--reverse", "-z", "--no-color",
		"--format=%H%x1f%P%x1f%an%x1f%ae%x1f%cn%x1f%ce%x1f%s",
		headOID,
	}
	for _, ex := range exclude {
		oid, err := resolveCommit(ctx, repoDir, ex)
		if err != nil {
			return nil, fmt.Errorf("resolve %q: %w", ex, err)
		}
		flags = append(flags, "^"+oid)
	}
	out, err := Run(ctx, Cmd{
		Dir: repoDir,
		// The mailmap must not change the identities that are checked: the
		// check is about what the commit records.
		Config: []string{"log.mailmap=false", "log.showSignature=false"},
		// Replace refs could show a commit other than the one that is pushed.
		Env:   []string{"GIT_NO_REPLACE_OBJECTS=1"},
		Sub:   "log",
		Flags: flags,
	})
	if err != nil {
		return nil, fmt.Errorf("list commits: %w", err)
	}

	var commits []commitInfo
	for _, rec := range strings.Split(out, "\x00") {
		rec = strings.TrimPrefix(rec, "\n")
		if rec == "" {
			continue
		}
		// The subject is last, so a separator inside it stays in it. A
		// separator in a name moves the fields after it, which can only make
		// an identity differ from the configured one.
		f := strings.SplitN(rec, "\x1f", 7)
		if len(f) != 7 || !isObjectID(f[0]) {
			return nil, fmt.Errorf("unexpected log record %q", rec)
		}
		var parents []string
		if f[1] != "" {
			parents = strings.Split(f[1], " ")
		}
		commits = append(commits, commitInfo{
			oid:       f[0],
			parents:   parents,
			author:    CommitIdentity{Name: f[2], Email: f[3]},
			committer: CommitIdentity{Name: f[4], Email: f[5]},
			subject:   f[6],
		})
	}
	return commits, nil
}

// treeChange is one path of a raw diff. For a merge, parentModes has one mode
// per parent.
type treeChange struct {
	parentModes []string
	resultMode  string
	resultOID   string
	path        string
}

// commitChanges returns the paths that c changes: against its parent, or for
// a merge, the paths whose result differs from every parent.
func commitChanges(ctx context.Context, repoDir string, c commitInfo) ([]treeChange, error) {
	flags := []string{
		"-r", "--raw", "-z", "--no-renames", "--no-commit-id",
		"--ignore-submodules=none", "--root",
	}
	if len(c.parents) > 1 {
		flags = append(flags, "-c")
	}
	flags = append(flags, c.oid)
	out, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Env:   []string{"GIT_NO_REPLACE_OBJECTS=1"},
		Sub:   "diff-tree",
		Flags: flags,
	})
	if err != nil {
		return nil, fmt.Errorf("diff commit %s: %w", c.oid, err)
	}
	changes, err := parseRawDiff(out)
	if err != nil {
		return nil, fmt.Errorf("diff commit %s: %w", c.oid, err)
	}
	return changes, nil
}

// parseRawDiff reads `diff-tree --raw -z` output, plain or combined. Each
// entry is a header and a path, each ended by NUL. The header starts with one
// colon per parent, then holds a mode per parent and the result mode, an
// object id per parent and the result object id, and the status.
func parseRawDiff(out string) ([]treeChange, error) {
	parts := strings.Split(out, "\x00")
	var changes []treeChange
	for i := 0; i < len(parts); i++ {
		header := strings.TrimPrefix(parts[i], "\n")
		if header == "" {
			continue
		}
		if i+1 >= len(parts) {
			return nil, fmt.Errorf("raw diff entry %q has no path", header)
		}
		path := parts[i+1]
		i++

		colons := len(header) - len(strings.TrimLeft(header, ":"))
		if colons == 0 {
			return nil, fmt.Errorf("unexpected raw diff entry %q", header)
		}
		fields := strings.Fields(header[colons:])
		if len(fields) != 2*(colons+1)+1 {
			return nil, fmt.Errorf("unexpected raw diff entry %q", header)
		}
		modes := fields[:colons+1]
		oids := fields[colons+1 : 2*(colons+1)]
		for _, oid := range oids {
			if !isObjectID(oid) {
				return nil, fmt.Errorf("raw diff entry %q has an abbreviated object id", header)
			}
		}
		changes = append(changes, treeChange{
			parentModes: modes[:colons],
			resultMode:  modes[colons],
			resultOID:   oids[colons],
			path:        path,
		})
	}
	return changes, nil
}

// gitlinkChange returns why e changes a gitlink, or "" when it does not.
func gitlinkChange(e treeChange) string {
	inParent := false
	inAllParents := true
	for _, m := range e.parentModes {
		if m == gitlinkMode {
			inParent = true
		} else {
			inAllParents = false
		}
	}
	inResult := e.resultMode == gitlinkMode
	switch {
	case inResult && !inParent:
		return fmt.Sprintf("adds the submodule %q", e.path)
	case inResult:
		return fmt.Sprintf("moves the submodule %q", e.path)
	case inParent && e.resultMode == nullMode && inAllParents:
		return fmt.Sprintf("removes the submodule %q", e.path)
	case inParent:
		return fmt.Sprintf("replaces the submodule %q", e.path)
	}
	return ""
}

type lfsCandidate struct {
	commit int
	blob   string
	path   string
}

// lfsPointers returns the blobs among candidates that are Git LFS pointers.
// It reads the sizes of all blobs first and the content of the small ones
// only, so a large file is never read.
func lfsPointers(ctx context.Context, repoDir string, candidates []lfsCandidate) (map[string]bool, error) {
	seen := map[string]bool{}
	var blobs []string
	for _, c := range candidates {
		if !seen[c.blob] {
			seen[c.blob] = true
			blobs = append(blobs, c.blob)
		}
	}
	if len(blobs) == 0 {
		return nil, nil
	}

	sizes, err := Run(ctx, Cmd{
		Dir:   repoDir,
		Sub:   "cat-file",
		Flags: []string{"--batch-check=%(objectname) %(objecttype) %(objectsize)"},
		Stdin: strings.Join(blobs, "\n") + "\n",
	})
	if err != nil {
		return nil, fmt.Errorf("read blob sizes: %w", err)
	}
	var small []string
	for _, line := range strings.Split(strings.TrimSpace(sizes), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "blob" {
			return nil, fmt.Errorf("unexpected blob info %q", line)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("unexpected blob info %q", line)
		}
		if size < maxLFSPointerSize {
			small = append(small, f[0])
		}
	}
	if len(small) == 0 {
		return nil, nil
	}

	var content bytes.Buffer
	if _, err := Run(ctx, Cmd{
		Dir:    repoDir,
		Sub:    "cat-file",
		Flags:  []string{"--batch"},
		Stdin:  strings.Join(small, "\n") + "\n",
		Stdout: &content,
	}); err != nil {
		return nil, fmt.Errorf("read blobs: %w", err)
	}

	pointers := map[string]bool{}
	r := bufio.NewReader(&content)
	for range small {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("read blobs: %w", err)
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected blob header %q", line)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size < 0 || size >= maxLFSPointerSize {
			return nil, fmt.Errorf("unexpected blob header %q", line)
		}
		data := make([]byte, size+1) // the content and its trailing newline
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("read blob %s: %w", f[0], err)
		}
		for _, prefix := range lfsPointerPrefixes {
			if bytes.HasPrefix(data[:size], prefix) {
				pointers[f[0]] = true
			}
		}
	}
	return pointers, nil
}
