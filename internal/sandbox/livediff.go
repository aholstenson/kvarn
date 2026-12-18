package sandbox

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
)

// LiveWorkspace reads the workspace of a running VM as it is at this moment,
// while the agent may still work in it. A read never changes what the agent
// sees: it stages into a private copy of the index, so the agent's own git
// commands find the real index, HEAD and refs as they left them.
//
// A read is a snapshot: SnapshotWorkspace records the workspace as a git tree
// in the guest's object store, and the other two methods read that tree. The
// tree hash is a cheap content check, because two snapshots of the same
// content give the same hash.
type LiveWorkspace interface {
	// SnapshotWorkspace records the workspace, without the files .gitignore
	// excludes, as a tree and returns its hash.
	SnapshotWorkspace(ctx context.Context) (string, error)
	// DiffWorkspace returns the unified diff from the commit base to the tree
	// a snapshot returned, cut at maxBytes.
	DiffWorkspace(ctx context.Context, base, tree string, maxBytes int) (WorkspaceDiff, error)
	// ReadWorkspaceFile returns one entry of the tree a snapshot returned,
	// with its content cut at maxBytes.
	ReadWorkspaceFile(ctx context.Context, tree, path string, maxBytes int) (TreeFile, error)
	// WorkspaceMergeBase returns the merge base of the guest's HEAD and the
	// first of upstreams that names a commit in the guest and shares an
	// ancestor with HEAD. It returns "" when none of them does, for example
	// in a shallow history. Each upstream is an object id or a full ref name
	// (refs/...).
	WorkspaceMergeBase(ctx context.Context, upstreams []string) (string, error)
}

// WorkspaceDiff is a diff read from the guest.
type WorkspaceDiff struct {
	// Diff is the unified diff in git's format. It can stop in the middle of
	// a UTF-8 sequence when Truncated is set.
	Diff string
	// Truncated is set when the diff was longer than the limit.
	Truncated bool
	// Paths are the paths that differ. The list is complete also when the
	// diff is cut.
	Paths []string
}

// TreeFile is one entry of a git tree, read by path.
type TreeFile struct {
	// Exists is false when the tree has no file at the path, or has a
	// directory there. The other fields are then empty.
	Exists bool
	// Mode is the git mode of the entry: one of 100644, 100755, 120000 (a
	// symlink, whose content is the link target) or 160000 (a submodule, whose
	// content is the commit it points to).
	Mode string
	// Size is the full size of the content in bytes.
	Size int64
	// Content is the content, cut at the limit.
	Content []byte
	// Truncated is set when Content is shorter than Size.
	Truncated bool
}

// liveReadTimeout bounds each guest command of a live read, in seconds. A read
// that takes longer is not worth the wait: the caller can use the last
// checkpoint instead.
const liveReadTimeout = 60

// stageCopyScript stages the whole workspace into a copy of the index and
// leaves GIT_INDEX_FILE pointing at the copy, so the commands that follow it
// in the same script read the staged state. The copy keeps the stat data of
// the real index, so git reads only the files that changed since the agent's
// last git command. `cp -p` also keeps the time of the index file: git finds an
// entry that changed in the same second as the index was written because that
// entry is as new as the index file, and a newer copy would hide the change.
// The real index is only read; the copy is removed on exit,
// so a script that uses this must not set its own EXIT trap.
//
// The index is copied, not shared, because `git add` on the real index would
// show up in the agent's own `git status` and `git diff --cached`. The copy
// is in the temp directory and not in the worktree, so it never becomes part
// of what it stages.
//
// The staged tree must be the worktree as the agent's commands and the
// validation steps see it. Some index settings make `git add -A` skip files
// that changed, so the copy does not use them:
//
//   - An assume-unchanged bit is cleared on every entry of the copy, so a
//     changed or deleted file is staged.
//   - A skip-worktree bit is cleared on each entry whose path is in the
//     worktree, so a changed file is staged. An entry whose path is not in the
//     worktree keeps the bit: a sparse checkout leaves such a file out of the
//     worktree on purpose, and the tree keeps the file as the index has it
//     and does not delete it.
//   - Sparse checkout is off for the commands that read the copy, so an
//     untracked file outside the sparse patterns is staged, and a sparse
//     index is expanded to one entry for each file.
//   - core.ignoreStat and core.fsmonitor are off, so git compares each entry
//     with the file and does not trust a mark that says it is unchanged.
//
// A first pass looks for assume-unchanged and skip-worktree entries and the
// other passes run only when it finds one. Thus a usual index keeps its
// stat data and the fast path. `ls-files -v` shows assume-unchanged as a
// lower-case tag ("h", "s") and skip-worktree as "S" or "s". The paths go
// through -z and xargs -0, so a path with a space or a newline is safe. The
// passes run from the top of the worktree, because ls-files gives paths
// relative to the current directory and the existence check reads them.
//
// The live diff (SnapshotWorkspace) and the WIP commit of a sync
// (CaptureWorkspace) both use this script, so the diff that a person reads
// shows the same tree that a submit delivers.
const stageCopyScript = `index=$(git rev-parse --git-path index)
tmp=$(mktemp "${TMPDIR:-/tmp}/kvarn-live-index.XXXXXX")
trap 'rm -f "$tmp" "$tmp.lock"' EXIT
if [ -f "$index" ]; then cp -p "$index" "$tmp"; else rm -f "$tmp"; fi
export GIT_INDEX_FILE="$tmp"
stagegit() { git -c core.sparseCheckout=false -c core.ignoreStat=false -c core.fsmonitor=false "$@"; }
if stagegit ls-files -v | grep -q '^[hsS] '; then
	(
	cd "$(git rev-parse --show-toplevel)"
	stagegit ls-files -z -v | xargs -0 sh -c '
		for r; do case $r in [hs]\ *) printf "%s\0" "${r#??}";; esac; done' sh |
		stagegit update-index --no-assume-unchanged -z --stdin
	stagegit ls-files -z -v | xargs -0 sh -c '
		for r; do
			case $r in [Ss]\ *)
				p=${r#??}
				if [ -e "$p" ] || [ -L "$p" ]; then printf "%s\0" "$p"; fi;;
			esac
		done' sh |
		stagegit update-index --no-skip-worktree -z --stdin
	)
fi
stagegit add -A`

// liveSnapshotScript stages the whole workspace into a copy of the index and
// writes the result as a tree. See stageCopyScript.
const liveSnapshotScript = "set -e\n" + stageCopyScript + "\ngit write-tree"

// SnapshotWorkspace records the workspace in workspaceDir as a git tree and
// returns its hash. See LiveWorkspace.
//
// The commands run as the unprivileged user, the same as the agent's own
// commands and ExtractChanges, so the objects that `git add` writes into
// .git/objects belong to that user and the agent's later git commands can
// use and replace them.
func SnapshotWorkspace(ctx context.Context, runner RunnerProxy, workspaceDir string) (string, error) {
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", liveSnapshotScript, "sh"},
		WorkingDir:     workspaceDir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return "", fmt.Errorf("snapshot the workspace: %w", err)
	}
	if resp.ExitCode != 0 {
		return "", fmt.Errorf("snapshot the workspace failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	out := strings.TrimSpace(resp.Stdout)
	// A login shell can print before the command does, so only the last line
	// is the tree.
	if i := strings.LastIndexByte(out, '\n'); i >= 0 {
		out = out[i+1:]
	}
	if !isObjectID(out) {
		return "", fmt.Errorf("snapshot the workspace: git write-tree returned %q", out)
	}
	return out, nil
}

// diffScript writes the diff and stops after $3 bytes. head closes the pipe
// once it has enough, so a large diff is never made whole.
const diffScript = `git diff --no-color --no-ext-diff --binary "$1" "$2" | head -c "$3"`

// DiffWorkspace returns the diff from the commit base to tree in the guest.
// See LiveWorkspace.
func DiffWorkspace(ctx context.Context, runner RunnerProxy, workspaceDir, base, tree string, maxBytes int) (WorkspaceDiff, error) {
	if !isObjectID(base) || !isObjectID(tree) {
		return WorkspaceDiff{}, fmt.Errorf("diff the workspace: %q and %q must be object ids", base, tree)
	}
	maxBytes = max(maxBytes, 0)

	// The path list comes first and without a limit. It also checks that
	// both revisions exist, which the cut diff below cannot report: its exit
	// status is the one of head.
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"diff", "--name-only", "-z", "--no-renames", base, tree},
		WorkingDir:     workspaceDir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return WorkspaceDiff{}, fmt.Errorf("list the changed paths: %w", err)
	}
	if resp.ExitCode != 0 {
		return WorkspaceDiff{}, fmt.Errorf("list the changed paths failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	var paths []string
	for _, p := range strings.Split(resp.Stdout, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return WorkspaceDiff{}, nil
	}

	// One byte more than the limit shows whether the diff is longer.
	resp, err = runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", diffScript, "sh", base, tree, strconv.Itoa(maxBytes + 1)},
		WorkingDir:     workspaceDir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return WorkspaceDiff{}, fmt.Errorf("diff the workspace: %w", err)
	}
	if resp.ExitCode != 0 {
		return WorkspaceDiff{}, fmt.Errorf("diff the workspace failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	diff := resp.Stdout
	truncated := false
	if len(diff) > maxBytes {
		diff = diff[:maxBytes]
		truncated = true
	}
	return WorkspaceDiff{Diff: diff, Truncated: truncated, Paths: paths}, nil
}

// mergeBaseScript prints the merge base of HEAD and the first of its
// arguments that names a commit and has one, after a marker. It prints the
// marker with "-" when none has. An upstream that the guest does not have,
// such as a commit the host fetched after the guest's last fetch, is skipped.
const mergeBaseScript = `for rev; do
	c=$(git rev-parse --verify --quiet "$rev^{commit}") || continue
	if mb=$(git merge-base HEAD "$c" 2>/dev/null); then
		printf 'kvarn-merge-base %s\n' "$mb"
		exit 0
	fi
done
printf 'kvarn-merge-base -\n'`

// WorkspaceMergeBase returns the merge base of the guest's HEAD and the first
// usable upstream. See LiveWorkspace.
func WorkspaceMergeBase(ctx context.Context, runner RunnerProxy, workspaceDir string, upstreams []string) (string, error) {
	if len(upstreams) == 0 {
		return "", nil
	}
	for _, u := range upstreams {
		// A name that starts with "-" would be read as an option.
		if !isObjectID(u) && !strings.HasPrefix(u, "refs/") {
			return "", fmt.Errorf("find the merge base: %q is not an object id or a full ref name", u)
		}
	}
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           append([]string{"-c", mergeBaseScript, "sh"}, upstreams...),
		WorkingDir:     workspaceDir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return "", fmt.Errorf("find the merge base: %w", err)
	}
	if resp.ExitCode != 0 {
		return "", fmt.Errorf("find the merge base failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	fields, ok := markedLine(resp.Stdout, "kvarn-merge-base")
	if !ok || len(fields) != 1 {
		return "", fmt.Errorf("find the merge base: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	if fields[0] == "-" {
		return "", nil
	}
	if !isObjectID(fields[0]) {
		return "", fmt.Errorf("find the merge base: %q is not an object id", fields[0])
	}
	return fields[0], nil
}

// blobScript prints the size of the blob $1 on the first line, then at most
// $2 bytes of its content as base64. The content goes through base64 because
// the runner reports output as text and replaces bytes that are not UTF-8.
const blobScript = `set -e
git cat-file -s "$1"
git cat-file blob "$1" | head -c "$2" | base64`

// ReadWorkspaceFile reads the entry at path in tree, from the guest's object
// store. See LiveWorkspace.
//
// The entry comes from the tree and not from the file system, so a symlink in
// the workspace gives its target as content and is never followed out of the
// worktree.
func ReadWorkspaceFile(ctx context.Context, runner RunnerProxy, workspaceDir, tree, path string, maxBytes int) (TreeFile, error) {
	if !isObjectID(tree) {
		return TreeFile{}, fmt.Errorf("read %s: %q must be an object id", path, tree)
	}
	if err := ValidateRepoPath(path); err != nil {
		return TreeFile{}, err
	}
	maxBytes = max(maxBytes, 0)

	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"--literal-pathspecs", "ls-tree", "--full-tree", "-z", tree, "--", path},
		WorkingDir:     workspaceDir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return TreeFile{}, fmt.Errorf("look up %s: %w", path, err)
	}
	if resp.ExitCode != 0 {
		return TreeFile{}, fmt.Errorf("look up %s failed (exit %d): %s", path, resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	entry, ok, err := ParseTreeEntry(resp.Stdout, path)
	if err != nil || !ok {
		return TreeFile{}, err
	}
	if entry.Mode == gitModeSubmodule {
		return TreeFile{Exists: true, Mode: entry.Mode, Size: int64(len(entry.Object)), Content: []byte(entry.Object)}, nil
	}

	resp, err = runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", blobScript, "sh", entry.Object, strconv.Itoa(maxBytes)},
		WorkingDir:     workspaceDir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return TreeFile{}, fmt.Errorf("read %s: %w", path, err)
	}
	if resp.ExitCode != 0 {
		return TreeFile{}, fmt.Errorf("read %s failed (exit %d): %s", path, resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	sizeLine, encoded, _ := strings.Cut(resp.Stdout, "\n")
	size, err := strconv.ParseInt(strings.TrimSpace(sizeLine), 10, 64)
	if err != nil {
		return TreeFile{}, fmt.Errorf("read %s: unexpected size %q", path, sizeLine)
	}
	content, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(encoded), ""))
	if err != nil {
		return TreeFile{}, fmt.Errorf("read %s: decode the content: %w", path, err)
	}
	return TreeFile{
		Exists:    true,
		Mode:      entry.Mode,
		Size:      size,
		Content:   content,
		Truncated: int64(len(content)) < size,
	}, nil
}

// TreeEntry is one record of `git ls-tree -z`.
type TreeEntry struct {
	Mode   string
	Type   string
	Object string
	Path   string
}

// ParseTreeEntry finds the record for path in `git ls-tree -z` output. It
// reports false when there is none, or when the record is a directory: the
// tree then has no file at that path.
func ParseTreeEntry(output, path string) (TreeEntry, bool, error) {
	for _, record := range strings.Split(output, "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		if !ok {
			return TreeEntry{}, false, fmt.Errorf("malformed git ls-tree record %q", record)
		}
		parts := strings.Fields(meta)
		if len(parts) != 3 {
			return TreeEntry{}, false, fmt.Errorf("malformed git ls-tree record %q", record)
		}
		if name != path {
			continue
		}
		e := TreeEntry{Mode: parts[0], Type: parts[1], Object: parts[2], Path: name}
		switch e.Mode {
		case gitModeRegular, gitModeExecutable, gitModeSymlink, gitModeSubmodule:
			return e, true, nil
		default:
			// A directory, or a mode git does not write for a file.
			return TreeEntry{}, false, nil
		}
	}
	return TreeEntry{}, false, nil
}

// ErrInvalidRepoPath is the error ValidateRepoPath returns.
var ErrInvalidRepoPath = errors.New("invalid repository path")

// ValidateRepoPath checks that path names an entry inside the repository: a
// relative, clean path with forward slashes and no "." or ".." part.
func ValidateRepoPath(path string) error {
	if problem := relPathProblem(path, "the repository root"); problem != "" {
		return fmt.Errorf("%w: %s", ErrInvalidRepoPath, problem)
	}
	return nil
}

// relPathProblem says what is wrong with path as a relative, clean path below
// root, or returns "" when nothing is. root only names the directory in the
// message.
func relPathProblem(path, root string) string {
	switch {
	case path == "":
		return "the path is empty"
	case strings.ContainsRune(path, 0):
		return "the path contains a NUL byte"
	case strings.HasPrefix(path, "/"):
		return fmt.Sprintf("%q is absolute; give a path relative to %s", path, root)
	}
	for _, part := range strings.Split(path, "/") {
		switch part {
		case "":
			return fmt.Sprintf("%q has an empty part", path)
		case ".", "..":
			return fmt.Sprintf("%q has a %q part", path, part)
		}
	}
	return ""
}

// objectIDRe matches a full object id in either hash format git supports.
var objectIDRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func isObjectID(s string) bool { return objectIDRe.MatchString(s) }

// SnapshotWorkspace records the session's workspace as a tree. See
// LiveWorkspace.
func (s *Session) SnapshotWorkspace(ctx context.Context) (string, error) {
	runner := s.BareRunner()
	if runner == nil {
		return "", ErrRunnerDisconnected
	}
	return SnapshotWorkspace(ctx, runner, s.WorkingDir)
}

// DiffWorkspace returns the diff from base to a snapshot tree. See
// LiveWorkspace.
func (s *Session) DiffWorkspace(ctx context.Context, base, tree string, maxBytes int) (WorkspaceDiff, error) {
	runner := s.BareRunner()
	if runner == nil {
		return WorkspaceDiff{}, ErrRunnerDisconnected
	}
	return DiffWorkspace(ctx, runner, s.WorkingDir, base, tree, maxBytes)
}

// WorkspaceMergeBase returns the merge base of HEAD and the first usable
// upstream. See LiveWorkspace.
func (s *Session) WorkspaceMergeBase(ctx context.Context, upstreams []string) (string, error) {
	runner := s.BareRunner()
	if runner == nil {
		return "", ErrRunnerDisconnected
	}
	return WorkspaceMergeBase(ctx, runner, s.WorkingDir, upstreams)
}

// ReadWorkspaceFile reads one entry of a snapshot tree. See LiveWorkspace.
func (s *Session) ReadWorkspaceFile(ctx context.Context, tree, path string, maxBytes int) (TreeFile, error) {
	runner := s.BareRunner()
	if runner == nil {
		return TreeFile{}, ErrRunnerDisconnected
	}
	return ReadWorkspaceFile(ctx, runner, s.WorkingDir, tree, path, maxBytes)
}
