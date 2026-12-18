package preview

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// The state scripts run as root in the guest. They take every path as an
// argument and never as part of the script text, because the declared state
// paths come from kvarn.yml, which a branch can change.
//
// The kvarn user owns its home directory and can put a symlink anywhere in it.
// Root follows a symlink in mkdir, chown, the tar extraction and the tar
// archive (for the directories above each path that tar is given). So each
// script stops when a path, or a directory above it, is a symlink that root
// does not own. The symlinks of the system, which root owns, stay usable.

// refuseSymlinkFunc defines the shell function refuse_symlink. It exits with
// refusedSymlink when the path $1, or a directory above it, is a symlink that
// root does not own.
const refuseSymlinkFunc = `refuse_symlink() {
	_d=$1
	while :; do
		if [ -n "$(find "$_d" -prune -type l ! -user 0 2>/dev/null)" ]; then
			echo "$_d is a symlink that root does not own" >&2
			exit 4
		fi
		[ "$_d" = / ] && break
		_d=$(dirname -- "$_d")
	done
}
`

// ownDirsScript makes each directory in $@ that does not exist and gives it
// to the kvarn user. Give the directories parent first.
//
// It changes the owner only of a directory that it made. A directory that
// exists already keeps its owner: a state path can be a system directory, and
// the kvarn user must not get it. chown -h changes a symlink that appears
// after the check, never the directory that it points to, and mkdir -p does
// not make anything through a symlink that is at the path itself.
const ownDirsScript = `set -e
` + refuseSymlinkFunc + `for dir in "$@"; do
	refuse_symlink "$dir"
	if [ ! -e "$dir" ] && [ ! -L "$dir" ]; then
		mkdir -p -- "$dir"
		chown -h kvarn:kvarn -- "$dir"
	fi
done`

// captureScript archives the state roots $2... into the archive $1. Each root
// is given to tar relative to /, so that one archive holds paths from anywhere
// in the guest and the restore puts each one back where it was. It exits with
// nothingToCapture when none of the roots exists.
//
// tar without -h stores a symlink as a symlink and does not go into it, so
// only the directories above each root need the check.
const captureScript = `set -e
` + refuseSymlinkFunc + `archive=$1
shift
rm -f -- "$archive"
for root in "$@"; do
	shift
	if [ -e "$root" ] || [ -L "$root" ]; then
		refuse_symlink "$root"
		set -- "$@" "${root#/}"
	fi
done
if [ "$#" -eq 0 ]; then exit 3; fi
tar -C / --zstd -cf "$archive" -- "$@"`

// restoreScript extracts the state roots $2... from the archive $1.
//
// tar gets the roots as member names, so it writes nothing outside them, also
// when the archive holds other paths. A path that kvarn.yml no longer
// declares can be a symlink now. GNU tar follows a symlink that exists on
// disk in the path of a member, so the script stops when a root, a directory
// above it or anything below it is a symlink that root does not own. A
// symlink in the archive that points outside (an absolute target or one with
// "..") is first made as a placeholder file, so a later member cannot go
// through it.
//
// The extraction keeps the owners and the modes of the archive, also of the
// directories that exist: a database refuses a data directory with the wrong
// owner or mode, and the files of a rootless container belong to other user
// IDs. --numeric-owner takes the IDs as they are and does not look up names.
const restoreScript = `set -e
` + refuseSymlinkFunc + `archive=$1
shift
for root in "$@"; do
	refuse_symlink "$root"
	link=
	if [ -e "$root" ]; then
		link=$(find "$root" -type l ! -user 0 -print -quit)
	fi
	if [ -n "$link" ]; then
		echo "$link is a symlink that root does not own" >&2
		exit 4
	fi
done
for root in "$@"; do
	shift
	set -- "$@" "${root#/}"
done
if [ "$#" -gt 0 ]; then
	tar -C / --zstd --numeric-owner --no-wildcards -xf "$archive" -- "$@"
fi
rm -f -- "$archive"`

// hasStateScript exits 0 when the directory $1 holds an entry or one of the
// paths $2... exists.
const hasStateScript = `dir=$1
shift
if [ -d "$dir" ] && [ -n "$(ls -A -- "$dir" 2>/dev/null)" ]; then exit 0; fi
for p in "$@"; do
	if [ -e "$p" ]; then exit 0; fi
done
exit 1`

// stateRoots returns the guest directories that a preview's state archive
// holds: the state directory and the declared paths. A path below another
// root is left out, because the archive holds it already, and a restore must
// not extract the same members twice.
//
// project.Load refuses a state path outside the kvarn home already. The check
// is done again here, before root acts on a path, so that a path that did not
// come through Load cannot reach a system directory.
func stateRoots(st project.PreviewState) ([]string, error) {
	all := append([]string{project.GuestPreviewState}, st.Paths...)
	cleaned := make([]string, 0, len(all))
	for _, p := range all {
		c := path.Clean(p)
		if err := project.CheckDataPath(c); err != nil {
			return nil, fmt.Errorf("preview state path %q: %w", p, err)
		}
		cleaned = append(cleaned, c)
	}

	roots := make([]string, 0, len(cleaned))
	for i, p := range cleaned {
		keep := true
		for j, other := range cleaned {
			if i == j {
				continue
			}
			// Of two equal paths, keep the first.
			if nestsUnder(p, other) && (p != other || j < i) {
				keep = false
				break
			}
		}
		if keep {
			roots = append(roots, p)
		}
	}
	return roots, nil
}

// ownedStateDirs returns the directories to make before a restore, parent
// first: for each root, the directories that sandbox.OwnedDirs names.
func ownedStateDirs(roots []string) []string {
	seen := make(map[string]struct{})
	var dirs []string
	for _, root := range roots {
		for _, d := range sandbox.OwnedDirs(root) {
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
			dirs = append(dirs, d)
		}
	}
	// A path sorts before every path below it, so this puts each parent
	// before its children.
	sort.Strings(dirs)
	return dirs
}

// nestsUnder reports whether p is root or sits below it.
func nestsUnder(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

// The set-user-ID and set-group-ID bits of a tar header mode.
const (
	cISUID = 0o4000
	cISGID = 0o2000
)

// errBadStateArchive is the error of a state archive that a restore refuses.
var errBadStateArchive = errors.New("preview state archive is not safe to unpack")

// archiveRoots reads a zstd-compressed tar archive and returns the roots, in
// the order given, that hold at least one member of it. The restore extracts
// only these roots.
//
// It refuses an archive with a member name or a hard link target that has a
// ".." element, and a hard link that points outside the extracted roots: tar
// would make that link to any file of the guest. It also refuses a set-user-ID
// or set-group-ID member that root owns, because the restore keeps owners and
// modes, and such a file in a directory of the kvarn user would give that user
// root. A capture of the kvarn user's files does not make one.
func archiveRoots(r io.Reader, roots []string) ([]string, error) {
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("read preview state archive: %w", err)
	}
	defer dec.Close()

	rel := make([]string, len(roots))
	for i, root := range roots {
		rel[i] = strings.TrimPrefix(root, "/")
	}

	present := make([]bool, len(roots))
	var links []string
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read preview state archive: %w", err)
		}
		name, err := memberName(hdr.Name)
		if err != nil {
			return nil, err
		}
		i := rootIndex(name, rel)
		if i < 0 {
			continue
		}
		present[i] = true
		if hdr.Mode&(cISUID|cISGID) != 0 && (hdr.Uid == 0 || hdr.Gid == 0) {
			return nil, fmt.Errorf("%w: member %q is set-user-ID or set-group-ID root", errBadStateArchive, hdr.Name)
		}
		if hdr.Typeflag == tar.TypeLink {
			links = append(links, hdr.Linkname)
		}
	}

	for _, link := range links {
		target, err := memberName(link)
		if err != nil {
			return nil, err
		}
		if i := rootIndex(target, rel); i < 0 || !present[i] {
			return nil, fmt.Errorf("%w: hard link to %q is outside the restored paths", errBadStateArchive, link)
		}
	}

	var out []string
	for i, root := range roots {
		if present[i] {
			out = append(out, root)
		}
	}
	return out, nil
}

// memberName returns a member name the way GNU tar extracts it: relative to
// the directory given with -C. It refuses a name with a ".." element.
func memberName(name string) (string, error) {
	for _, elem := range strings.Split(name, "/") {
		if elem == ".." {
			return "", fmt.Errorf("%w: member %q has a \"..\" element", errBadStateArchive, name)
		}
	}
	return path.Clean(strings.TrimLeft(name, "/")), nil
}

// rootIndex returns the index of the root in rel that name is or sits below,
// or -1.
func rootIndex(name string, rel []string) int {
	for i, root := range rel {
		if nestsUnder(name, root) {
			return i
		}
	}
	return -1
}

// prepareStateTransferDir makes stateTransferDir as root, or sets its mode
// when it exists.
func prepareStateTransferDir(ctx context.Context, proxy sandbox.RunnerProxy) error {
	execCtx, cancel := context.WithTimeout(ctx, GuestCallTimeout)
	defer cancel()
	resp, err := proxy.Exec(execCtx, &v1.ExecRequest{
		Command:    "install",
		Args:       []string{"-d", "-m", "0700", stateTransferDir},
		Privileged: true,
	})
	if err != nil {
		return fmt.Errorf("make %s: %w", stateTransferDir, err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("make %s: exit code %s: %s", stateTransferDir,
			FormatExitCode(resp.ExitCode), strings.TrimSpace(resp.Stderr))
	}
	return nil
}

// streamStateIn streams a state archive into stateTransferFile and reads the
// same bytes on the host, so that the roots it returns come from exactly the
// archive that the guest got.
func streamStateIn(ctx context.Context, proxy sandbox.RunnerProxy, archive io.Reader, roots []string) ([]string, error) {
	pr, pw := io.Pipe()
	type listing struct {
		roots []string
		err   error
	}
	listed := make(chan listing, 1)
	go func() {
		present, err := archiveRoots(pr, roots)
		// Read to the end, so that the stream into the guest never waits on
		// a reader that stopped early.
		_, _ = io.Copy(io.Discard, pr)
		listed <- listing{present, err}
	}()

	streamCtx, cancel := context.WithTimeout(ctx, GuestCallTimeout)
	err := proxy.StreamToGuest(streamCtx, stateTransferFile, io.TeeReader(archive, pw), 0)
	cancel()
	pw.Close()
	l := <-listed

	if err != nil {
		return nil, fmt.Errorf("stream preview state into the guest: %w", err)
	}
	if l.err != nil {
		return nil, l.err
	}
	return l.roots, nil
}

// runPrivileged runs one shell script in the guest as root, with args as its
// positional parameters, and turns a non-zero exit into an error naming what
// was being attempted.
func runPrivileged(ctx context.Context, proxy sandbox.RunnerProxy, what, script string, args ...string) error {
	execCtx, cancel := context.WithTimeout(ctx, GuestCallTimeout)
	defer cancel()
	resp, err := proxy.Exec(execCtx, &v1.ExecRequest{
		Command:    "sh",
		Args:       append([]string{"-c", script, "sh"}, args...),
		Privileged: true,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("%s: exit code %s: %s", what,
			FormatExitCode(resp.ExitCode), strings.TrimSpace(resp.Stderr))
	}
	return nil
}
