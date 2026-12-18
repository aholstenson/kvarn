package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/egress/link"
)

// GitRemotePort is the port of the git endpoint on the VM's gateway. The
// gateway also serves the image cache (5000 by default) and the Nix cache
// (5001 by default), and a project can open egress ports of its own. 4418 is
// not a default of a common service or development server, and it is not
// 9418, the git daemon port, which a project can open to reach a git://
// remote.
const GitRemotePort uint16 = 4418

// GitRemoteURL is the URL that git in the guest uses for the git endpoint of
// the host. See ConfigureRemote.
func GitRemoteURL() string {
	return fmt.Sprintf("http://%s:%d/repo.git", link.GatewayIP, GitRemotePort)
}

// gitSyncTimeout bounds each guest command of this file, in seconds. A bundle
// of a large history takes time to write, but a command that takes longer
// than this has stopped.
const gitSyncTimeout = 600

// gitCleanupTimeout bounds the removal of a temporary file. The removal runs
// also when the caller's context is cancelled, so it has its own limit.
const gitCleanupTimeout = 30 * time.Second

// WorkspaceSnapshot is the state of the guest repository as two commits.
type WorkspaceSnapshot struct {
	// Head is the commit of the guest's HEAD. It is "" when the repository
	// has no commit yet.
	Head string
	// WIP is a commit whose parent is Head and whose tree is the whole
	// worktree: tracked, untracked and deleted files, but not ignored files.
	// It is "" when the worktree equals Head. When Head is "", WIP is a
	// commit without a parent.
	WIP string
	// Operation is the git operation that the agent started and did not
	// finish, such as a merge that is not committed. While one is in
	// progress, WIP is not only the agent's own work: for a merge it holds
	// all the changes that the merge brings in. The zero value is
	// OperationNone.
	Operation GitOperation
	// OperationCommits are the commits that Operation applies: every commit
	// of MERGE_HEAD (more than one for an octopus merge), CHERRY_PICK_HEAD or
	// REVERT_HEAD. They are empty for a rebase and for git am.
	OperationCommits []string
}

// GitOperation names a git operation that can stop and wait for the user to
// finish it.
type GitOperation string

const (
	// OperationNone is no operation in progress.
	OperationNone GitOperation = ""
	// OperationMerge is a merge that is not committed: MERGE_HEAD exists.
	OperationMerge GitOperation = "merge"
	// OperationCherryPick is a cherry-pick that stopped: CHERRY_PICK_HEAD
	// exists.
	OperationCherryPick GitOperation = "cherry-pick"
	// OperationRevert is a revert that stopped: REVERT_HEAD exists.
	OperationRevert GitOperation = "revert"
	// OperationRebase is a rebase that stopped.
	OperationRebase GitOperation = "rebase"
	// OperationAm is a git am that stopped.
	OperationAm GitOperation = "am"
)

// knownOperations are the values that the capture script can report.
var knownOperations = map[GitOperation]bool{
	OperationMerge:      true,
	OperationCherryPick: true,
	OperationRevert:     true,
	OperationRebase:     true,
	OperationAm:         true,
}

// wipMessage is the message of a WIP commit. A WIP commit is never pushed:
// the host uses only its tree.
const wipMessage = "kvarn: uncommitted changes"

// captureScript writes the WIP commit of the workspace. It uses a copy of
// the index (stageCopyScript), and commit-tree writes a commit without a
// change to HEAD, a branch or a reflog.
//
// A guest that has no commit identity still gets its WIP commit: the
// identity of a WIP commit is not important, because only its tree is used.
const captureScript = "set -e\n" + stageCopyScript + `
tree=$(git write-tree)
head=$(git rev-parse --verify --quiet 'HEAD^{commit}') || head=
git var GIT_AUTHOR_IDENT >/dev/null 2>&1 || export GIT_AUTHOR_NAME=kvarn GIT_AUTHOR_EMAIL=kvarn@localhost
git var GIT_COMMITTER_IDENT >/dev/null 2>&1 || export GIT_COMMITTER_NAME=kvarn GIT_COMMITTER_EMAIL=kvarn@localhost
wip=
if [ -n "$head" ]; then
	if [ "$(git rev-parse "$head^{tree}")" != "$tree" ]; then
		wip=$(git -c commit.gpgsign=false commit-tree -p "$head" -m "$1" "$tree")
	fi
elif [ "$tree" != "$(git hash-object -t tree /dev/null)" ]; then
	wip=$(git -c commit.gpgsign=false commit-tree -m "$1" "$tree")
fi
printf 'kvarn-workspace %s %s\n' "${head:--}" "${wip:--}"
` + operationScript

// operationScript reports the git operation in progress, as the line
// "kvarn-operation <name> [commits...]", or "kvarn-operation -". It only
// reads: rev-parse resolves the pseudo-refs and --git-path finds the state
// files of the worktree. A rebase comes first, because a rebase that stops
// can also leave CHERRY_PICK_HEAD or MERGE_HEAD. rebase-apply is also the
// directory of git am, which writes the file "applying" in it.
const operationScript = `op=- commits=
if [ -d "$(git rev-parse --git-path rebase-merge)" ]; then
	op=rebase
elif [ -d "$(git rev-parse --git-path rebase-apply)" ]; then
	if [ -f "$(git rev-parse --git-path rebase-apply/applying)" ]; then op=am; else op=rebase; fi
elif git rev-parse -q --verify MERGE_HEAD >/dev/null; then
	op=merge
	commits=$(cat "$(git rev-parse --git-path MERGE_HEAD)" 2>/dev/null) || commits=$(git rev-parse -q --verify MERGE_HEAD) || commits=
elif commits=$(git rev-parse -q --verify CHERRY_PICK_HEAD); then
	op=cherry-pick
elif commits=$(git rev-parse -q --verify REVERT_HEAD); then
	op=revert
fi
printf 'kvarn-operation %s' "$op"
for c in $commits; do printf ' %s' "$c"; done
printf '\n'`

// CaptureWorkspace records the state of the guest repository in dir as a
// WorkspaceSnapshot. It never changes the agent's index, HEAD, branches or
// reflogs: it stages into a temporary copy of the index and makes the WIP
// commit with commit-tree. Only new objects are written. Assume-unchanged
// and skip-worktree bits and a sparse checkout do not hide a changed file
// from the WIP commit (see stageCopyScript).
//
// A detached HEAD is the same as a branch: Head is the commit it points to.
// In a repository without commits, Head is "" and WIP holds the worktree, or
// is "" when the worktree is empty too.
//
// It also reports a merge, cherry-pick, revert, rebase or git am that is in
// progress (Operation), without a change to its state.
//
// The commands run as the unprivileged user, so the objects they write
// belong to the same user as the agent's own objects.
func CaptureWorkspace(ctx context.Context, runner RunnerProxy, dir string) (WorkspaceSnapshot, error) {
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", captureScript, "sh", wipMessage},
		WorkingDir:     dir,
		TimeoutSeconds: gitSyncTimeout,
	})
	if err != nil {
		return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace: %w", err)
	}
	if resp.ExitCode != 0 {
		return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	fields, ok := markedLine(resp.Stdout, "kvarn-workspace")
	if !ok || len(fields) != 2 {
		return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	var snap WorkspaceSnapshot
	for i, v := range fields {
		if v == "-" {
			continue
		}
		if !isObjectID(v) {
			return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace: %q is not an object id", v)
		}
		if i == 0 {
			snap.Head = v
		} else {
			snap.WIP = v
		}
	}
	op, ok := markedLine(resp.Stdout, "kvarn-operation")
	if !ok || len(op) == 0 {
		return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	if op[0] != "-" {
		snap.Operation = GitOperation(op[0])
		if !knownOperations[snap.Operation] {
			return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace: unknown operation %q", op[0])
		}
	}
	for _, v := range op[1:] {
		if !isObjectID(v) {
			return WorkspaceSnapshot{}, fmt.Errorf("capture the workspace: %q is not an object id", v)
		}
		snap.OperationCommits = append(snap.OperationCommits, v)
	}
	return snap, nil
}

// Export refs are temporary. git bundle includes only named refs, so the
// commits get a name for the time it takes to write the bundle.
const (
	exportHeadRef = "refs/kvarn/export/head"
	exportWIPRef  = "refs/kvarn/export/wip"
)

// gitTransferRoot holds the transfer directories of ExportCommits and
// ImportCommits. Its parent, /var/lib, is writable only by root, so the
// unprivileged user cannot make or replace a path below it. A variable so
// that tests can use a directory of their own.
var gitTransferRoot = "/var/lib/kvarn-git"

// gitTransferUser is the user that the agent's commands run as.
var gitTransferUser = "kvarn"

// The runner reads and writes a streamed file as root and follows symlinks.
// A file that the agent can replace must therefore never be streamed: the
// agent could put a symlink to a root-only file in its place, and root would
// read that file out of the guest, or write over it. Each transfer uses a
// directory of its own below gitTransferRoot, which root makes and removes:
//
//	<root>/export.XXXXXX/       root, 0711, later 0700
//	<root>/export.XXXXXX/work/  the agent's user, 0700: git writes the bundle here
//	<root>/import.XXXXXX/       root, 0755: the runner writes the bundle here
//
// The agent's user cannot rename, replace or add entries in a directory that
// root owns, so of every path it can change only what is inside work/.

// transferPrepareScript makes a transfer directory as root. $1 is the root,
// $2 the kind (export or import), $3 the user that writes into work/.
const transferPrepareScript = `set -e
umask 022
mkdir -p "$1"
chmod 0755 "$1"
t=$(mktemp -d "$1/$2.XXXXXX")
if [ "$2" = export ]; then
	chmod 0711 "$t"
	mkdir -m 0700 "$t/work"
	chown "$3" "$t/work"
else
	chmod 0755 "$t"
fi
echo "kvarn-transfer $t"`

// exportScript writes a bundle of the commits that the host does not have,
// as the agent's user. $1 is the work directory, $2 the head commit or "",
// $3 the WIP commit or "", the other arguments are commits the host has.
//
// An excluded commit that the guest does not have is dropped: the agent can
// rewrite its history, and git then prunes the old commits. A commit that
// the guest does not have cannot be in the bundle, so nothing is lost.
//
// The export refs are deleted on exit, also on failure.
const exportScript = `set -e
work=$1 head=$2 wip=$3
shift 3
cleanup() {
	git update-ref -d ` + exportHeadRef + ` 2>/dev/null || true
	git update-ref -d ` + exportWIPRef + ` 2>/dev/null || true
}
trap cleanup EXIT
not=
for sha in "$@"; do
	if git cat-file -e "$sha^{commit}" 2>/dev/null; then not="$not $sha"; fi
done
refs=
if [ -n "$head" ]; then git update-ref ` + exportHeadRef + ` "$head"; refs="` + exportHeadRef + `"; fi
if [ -n "$wip" ]; then git update-ref ` + exportWIPRef + ` "$wip"; refs="$refs ` + exportWIPRef + `"; fi
count=$(git rev-list --count $refs --not --remotes=origin $not)
if [ "$count" = 0 ]; then
	echo "kvarn-export empty"
	exit 0
fi
git bundle create -q "$work/export.bundle" $refs --not --remotes=origin $not
echo "kvarn-export ready"`

// exportSealScript takes the bundle away from the agent's user, as root. $1
// is the transfer directory, $2 the user that wrote the bundle.
//
// After the chmod the user cannot reach the transfer directory any more, so
// the bundle that mv takes out of work/ is the entry that the checks see and
// that the runner later opens. mv moves a symlink as a symlink, and find
// does not follow one, so a symlink fails the check instead of being read.
// One link and the user's ownership refuse a hard link to a file of root.
// A process that kept the file open can still make it longer; the size
// limit of the transfer covers that.
const exportSealScript = `set -e
chmod 0700 "$1"
mv -f -- "$1/work/export.bundle" "$1/export.bundle"
if [ -z "$(find "$1/export.bundle" -prune -type f -user "$2" -links 1)" ]; then
	echo "the bundle is not a regular file of $2 with one link" >&2
	exit 3
fi
echo "kvarn-sealed" $(wc -c < "$1/export.bundle")`

// ErrBundleTooLarge is the error ExportCommits returns when the bundle is
// larger than its limit.
var ErrBundleTooLarge = errors.New("the commits are larger than the export limit")

// ExportCommits writes the commits of snap that the host does not have to w,
// as a git bundle. The bundle names snap.Head as refs/kvarn/export/head and,
// when snap.WIP is set, snap.WIP as refs/kvarn/export/wip.
//
// It excludes every commit reachable from exclude and from the guest's
// refs/remotes/origin/*, which the git endpoint of the host served. A commit
// of exclude that the guest does not have is ignored. git bundle leaves out a
// ref whose commit is excluded, so a bundle can name only the WIP ref: the
// host then has snap.Head already. Fetch the bundle with a refspec that does
// not require a ref (refs/kvarn/export/*:<dest>/*), then check that snap.Head
// exists.
//
// empty is true when the host has every commit already; then nothing is
// written to w. A bundle larger than maxBytes gives ErrBundleTooLarge; the
// limit is checked before the transfer and again while it runs. maxBytes of
// 0 or less is no limit. On an error w can hold part of the bundle.
//
// git runs as the agent's user, and root streams the bundle out only after
// it has moved the file where that user cannot reach it (see
// gitTransferRoot). A bundle that is not a regular file is refused. The
// export refs and the transfer directory are removed before ExportCommits
// returns. The agent's index, HEAD, branches and reflogs do not change. Two
// exports of one repository must not run at the same time, because they
// share the export refs.
func ExportCommits(ctx context.Context, runner RunnerProxy, dir string, snap WorkspaceSnapshot, exclude []string, maxBytes int64, w io.Writer) (empty bool, err error) {
	if snap.Head == "" && snap.WIP == "" {
		return true, nil
	}
	for _, sha := range []string{snap.Head, snap.WIP} {
		if sha != "" && !isObjectID(sha) {
			return false, fmt.Errorf("export commits: %q is not an object id", sha)
		}
	}
	for _, sha := range exclude {
		if !isObjectID(sha) {
			return false, fmt.Errorf("export commits: excluded %q is not an object id", sha)
		}
	}

	transfer, err := prepareTransfer(ctx, runner, "export")
	if err != nil {
		return false, fmt.Errorf("export commits: %w", err)
	}
	defer removeTransfer(ctx, runner, transfer)

	args := append([]string{"-c", exportScript, "sh", transfer + "/work", snap.Head, snap.WIP}, exclude...)
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           args,
		WorkingDir:     dir,
		TimeoutSeconds: gitSyncTimeout,
	})
	if err != nil {
		return false, fmt.Errorf("export commits: %w", err)
	}
	if resp.ExitCode != 0 {
		return false, fmt.Errorf("export commits failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	fields, ok := markedLine(resp.Stdout, "kvarn-export")
	if !ok || len(fields) != 1 || (fields[0] != "empty" && fields[0] != "ready") {
		return false, fmt.Errorf("export commits: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	if fields[0] == "empty" {
		return true, nil
	}

	resp, err = runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", exportSealScript, "sh", transfer, gitTransferUser},
		WorkingDir:     "/",
		TimeoutSeconds: liveReadTimeout,
		Privileged:     true,
	})
	if err != nil {
		return false, fmt.Errorf("export commits: %w", err)
	}
	if resp.ExitCode != 0 {
		return false, fmt.Errorf("export commits: take the bundle failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	fields, ok = markedLine(resp.Stdout, "kvarn-sealed")
	if !ok || len(fields) != 1 {
		return false, fmt.Errorf("export commits: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return false, fmt.Errorf("export commits: unexpected bundle size %q", fields[0])
	}
	if maxBytes > 0 && size > maxBytes {
		return false, fmt.Errorf("%w: the bundle is %d bytes, the limit is %d", ErrBundleTooLarge, size, maxBytes)
	}

	// Stopping the transfer is the only way to stop the guest from sending
	// more: a writer that only refuses bytes leaves the runner blocked on a
	// pipe that nobody reads.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cw := &cappedWriter{w: w, left: maxBytes, stop: cancel}
	if maxBytes <= 0 {
		cw.left = -1
	}
	err = runner.StreamFromGuest(streamCtx, transfer+"/export.bundle", cw)
	if cw.exceeded {
		return false, fmt.Errorf("%w: the bundle grew past %d bytes during the transfer", ErrBundleTooLarge, maxBytes)
	}
	if err != nil {
		return false, fmt.Errorf("export commits: %w", err)
	}
	return false, nil
}

// cappedWriter passes at most left bytes to w. A negative left is no limit.
type cappedWriter struct {
	w        io.Writer
	left     int64
	stop     func()
	exceeded bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.left < 0 {
		return c.w.Write(p)
	}
	if int64(len(p)) > c.left {
		c.exceeded = true
		c.stop()
		return 0, ErrBundleTooLarge
	}
	n, err := c.w.Write(p)
	c.left -= int64(n)
	return n, err
}

// RestoreWIP makes the worktree in dir equal to the tree of the commit wip,
// without a change to HEAD or the index. A file that wip has is written, a
// tracked file that wip does not have is deleted. An untracked file that wip
// does not have stays. After a checkout of the parent of wip, git status
// then shows the changes that wip holds, all of them unstaged.
//
// The LFS overrides are the ones of CheckoutWorktree: the guest must not run
// a smudge filter that authenticates to an LFS endpoint.
func RestoreWIP(ctx context.Context, runner RunnerProxy, dir, wip string) error {
	if !isObjectID(wip) {
		return fmt.Errorf("restore uncommitted changes: %q is not an object id", wip)
	}
	if err := requireCommit(ctx, runner, dir, wip); err != nil {
		return fmt.Errorf("restore uncommitted changes: %w", err)
	}
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command: "git",
		Args: []string{
			"-c", "filter.lfs.smudge=cat",
			"-c", "filter.lfs.required=false",
			"restore", "--source=" + wip, "--worktree", "--", ":/",
		},
		WorkingDir:     dir,
		TimeoutSeconds: gitSyncTimeout,
	})
	if err != nil {
		return fmt.Errorf("restore uncommitted changes: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("restore uncommitted changes failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// remoteScript points origin at $1 and makes it fetch every branch. A push
// URL is removed, so a push goes to the same endpoint, which refuses it with
// a clear message.
const remoteScript = `set -e
if git remote get-url origin >/dev/null 2>&1; then
	git remote set-url origin "$1"
else
	git remote add origin "$1"
fi
git config --unset-all remote.origin.pushurl 2>/dev/null || true
git config --replace-all remote.origin.fetch '+refs/heads/*:refs/remotes/origin/*'`

// ConfigureRemote points the remote origin of the repository in dir at url,
// with the fetch refspec +refs/heads/*:refs/remotes/origin/*. The
// remote-tracking refs that origin has stay, so the agent keeps what it
// fetched before. The setting goes into the repository's own config, so a
// snapshot of the VM keeps it and a new VM needs it again.
func ConfigureRemote(ctx context.Context, runner RunnerProxy, dir, url string) error {
	if url == "" || strings.ContainsAny(url, "\n\r\x00") {
		return fmt.Errorf("configure the git remote: invalid URL %q", url)
	}
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", remoteScript, "sh", url},
		WorkingDir:     dir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return fmt.Errorf("configure the git remote: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("configure the git remote failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// ImportCommits copies bundle, a git bundle of size bytes that the host
// made, into the guest and fetches refspecs from it into the repository in
// dir.
//
// The runner writes the bundle as root, so it goes into a transfer directory
// that root owns (see gitTransferRoot): in a directory of the agent's user, a
// symlink in place of the file would make root write somewhere else. git
// then reads it as the agent's user. The directory is removed before
// ImportCommits returns.
//
// git refuses a refspec that writes to the branch that is checked out, which
// keeps an import from changing the agent's worktree under it. FETCH_HEAD
// does not change.
func ImportCommits(ctx context.Context, runner RunnerProxy, dir string, bundle io.Reader, size int64, refspecs []string) error {
	if len(refspecs) == 0 {
		return errors.New("import commits: no refspecs")
	}
	for _, r := range refspecs {
		if r == "" || strings.HasPrefix(r, "-") || strings.ContainsAny(r, "\n\r\x00") {
			return fmt.Errorf("import commits: invalid refspec %q", r)
		}
	}

	transfer, err := prepareTransfer(ctx, runner, "import")
	if err != nil {
		return fmt.Errorf("import commits: %w", err)
	}
	defer removeTransfer(ctx, runner, transfer)

	path := transfer + "/import.bundle"
	if err := runner.StreamToGuest(ctx, path, bundle, size); err != nil {
		return fmt.Errorf("import commits: %w", err)
	}

	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", path}, refspecs...)
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           args,
		WorkingDir:     dir,
		TimeoutSeconds: gitSyncTimeout,
	})
	if err != nil {
		return fmt.Errorf("import commits: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("import commits: git fetch failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// AdoptCommit moves the guest's current branch, or a detached HEAD, to
// commit with `git reset --mixed`. The worktree does not change and the index
// becomes the tree of commit. When the tree of commit equals the worktree,
// git status is clean after it.
//
// The host uses it after it made a commit of its own from the guest's
// worktree, so the guest's history holds what the forge has. A merge in
// progress ends, because reset removes MERGE_HEAD.
func AdoptCommit(ctx context.Context, runner RunnerProxy, dir, commit string) error {
	if !isObjectID(commit) {
		return fmt.Errorf("adopt commit: %q is not an object id", commit)
	}
	if err := requireCommit(ctx, runner, dir, commit); err != nil {
		return fmt.Errorf("adopt commit: %w", err)
	}
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command: "git",
		Args: []string{
			"-c", "filter.lfs.smudge=cat",
			"-c", "filter.lfs.required=false",
			"reset", "--quiet", "--mixed", commit,
		},
		WorkingDir:     dir,
		TimeoutSeconds: gitSyncTimeout,
	})
	if err != nil {
		return fmt.Errorf("adopt commit: %w", err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("adopt commit: git reset failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// requireCommit fails when the guest repository has no commit sha.
func requireCommit(ctx context.Context, runner RunnerProxy, dir, sha string) error {
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "git",
		Args:           []string{"cat-file", "-e", sha + "^{commit}"},
		WorkingDir:     dir,
		TimeoutSeconds: liveReadTimeout,
	})
	if err != nil {
		return err
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("the repository has no commit %s", sha)
	}
	return nil
}

// transferDirRe matches the name of a transfer directory that mktemp made.
var transferDirRe = regexp.MustCompile(`^(export|import)\.[A-Za-z0-9]+$`)

// prepareTransfer makes a transfer directory of kind as root and returns its
// path. See gitTransferRoot.
func prepareTransfer(ctx context.Context, runner RunnerProxy, kind string) (string, error) {
	resp, err := runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", transferPrepareScript, "sh", gitTransferRoot, kind, gitTransferUser},
		WorkingDir:     "/",
		TimeoutSeconds: liveReadTimeout,
		Privileged:     true,
	})
	if err != nil {
		return "", fmt.Errorf("make a transfer directory: %w", err)
	}
	if resp.ExitCode != 0 {
		return "", fmt.Errorf("make a transfer directory failed (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	fields, ok := markedLine(resp.Stdout, "kvarn-transfer")
	if !ok || len(fields) != 1 || !isTransferDir(fields[0], kind) {
		return "", fmt.Errorf("make a transfer directory: unexpected output %q", strings.TrimSpace(resp.Stdout))
	}
	return fields[0], nil
}

// isTransferDir reports whether path is a transfer directory of kind
// directly below gitTransferRoot. Only such a path is removed, so output
// that a login shell adds cannot make the cleanup remove something else.
func isTransferDir(path, kind string) bool {
	name, ok := strings.CutPrefix(path, gitTransferRoot+"/")
	return ok && transferDirRe.MatchString(name) && strings.HasPrefix(name, kind+".")
}

// removeTransfer removes a transfer directory as root. rm does not follow
// the symlinks that the agent can put in work/. It runs also when ctx is
// cancelled, so a stopped transfer does not leave a bundle in the guest. A
// failure is not reported: a directory that stays is outside the worktree,
// where it changes nothing that the agent or the host reads.
func removeTransfer(ctx context.Context, runner RunnerProxy, path string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitCleanupTimeout)
	defer cancel()
	_, _ = runner.Exec(ctx, &v1.ExecRequest{
		Command:        "rm",
		Args:           []string{"-rf", "--", path},
		WorkingDir:     "/",
		TimeoutSeconds: uint32(gitCleanupTimeout / time.Second),
		Privileged:     true,
	})
}

// markedLine finds the last line of output that starts with marker and
// returns the fields after it. A login shell can print before the command
// does, so the result is found by its marker and not by its position.
func markedLine(output, marker string) ([]string, bool) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		fields := strings.Fields(lines[i])
		if len(fields) > 0 && fields[0] == marker {
			return fields[1:], true
		}
	}
	return nil, false
}
