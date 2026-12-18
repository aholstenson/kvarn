//go:build unix

package runner

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// A streamed file (UploadFileCommand, DownloadFileCommand) is opened by root,
// and the agent's user can change paths in its own directories while the
// runner works. A plain open follows a symlink in any component of the path,
// so a symlink that the agent puts in place of the file, or of a directory
// above it, would make root read a root-only file out of the guest or write
// over one. The rules below therefore apply to every streamed path:
//
//   - The path is absolute and clean. Each caller names a fixed location that
//     it chose, so a relative path or a ".." is a mistake, not a request.
//   - No component of the path is a symlink (openNoFollow).
//   - The file is a regular file with one link. A FIFO would hold the runner
//     until the agent writes to it, and a hard link would make the file one
//     that has another name somewhere else.
//   - Ownership changes go through the open file, never through the path, so
//     a path that changes after the open cannot move the change to another
//     file.
//
// The parent directory must exist: every caller makes it first, and a
// directory made by root here would be one more thing to make safely.

// checkStreamPath refuses a streamed path that is not absolute and clean.
func checkStreamPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return fmt.Errorf("streamed path %q must be an absolute, clean path to a file", path)
	}
	return nil
}

// openStreamSource opens path for an upload to the host.
func openStreamSource(path string) (*os.File, os.FileInfo, error) {
	if err := checkStreamPath(path); err != nil {
		return nil, nil, err
	}
	// O_NONBLOCK keeps the open of a FIFO from waiting for a writer; the
	// check in streamFile then refuses it.
	fd, err := openNoFollow(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, streamOpenError(path, err)
	}
	return streamFile(fd, path)
}

// openStreamDest opens path for a download from the host. The file is made
// with perm when it does not exist. An existing file is truncated only after
// the checks, so a refused file does not change.
func openStreamDest(path string, perm os.FileMode) (*os.File, error) {
	if err := checkStreamPath(path); err != nil {
		return nil, err
	}
	// O_NONBLOCK makes the open of a FIFO without a reader fail at once
	// instead of waiting for one.
	fd, err := openNoFollow(path, unix.O_WRONLY|unix.O_CREAT|unix.O_NONBLOCK, uint32(perm.Perm()))
	if err != nil {
		return nil, streamOpenError(path, err)
	}
	f, _, err := streamFile(fd, path)
	if err != nil {
		return nil, err
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, fmt.Errorf("truncate %s: %w", path, err)
	}
	return f, nil
}

// streamFile makes fd an *os.File when it is a regular file with one link,
// and closes it otherwise.
func streamFile(fd int, path string) (*os.File, os.FileInfo, error) {
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("streamed path %s is not a regular file", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && uint64(st.Nlink) != 1 {
		f.Close()
		return nil, nil, fmt.Errorf("streamed path %s has %d links, a streamed file must have one", path, st.Nlink)
	}
	return f, info, nil
}

// streamOpenError names the reason for a refused open. ELOOP is what both
// openat2 with RESOLVE_NO_SYMLINKS and O_NOFOLLOW give for a symlink.
func streamOpenError(path string, err error) error {
	switch {
	case errors.Is(err, unix.ELOOP):
		return fmt.Errorf("streamed path %s goes through a symlink: %w", path, err)
	case errors.Is(err, unix.ENOTDIR):
		return fmt.Errorf("streamed path %s goes through a symlink or a file that is not a directory: %w", path, err)
	case errors.Is(err, unix.ENXIO):
		return fmt.Errorf("streamed path %s is not a regular file: %w", path, err)
	default:
		return fmt.Errorf("open %s: %w", path, err)
	}
}

// openWalk opens path one component at a time from the root directory. Each
// directory is opened with O_NOFOLLOW and O_DIRECTORY and the last component
// with O_NOFOLLOW, so a symlink in any component makes the open fail. It is
// the fallback for a kernel without openat2, and the only method on other
// systems.
func openWalk(path string, flags int, perm uint32) (int, error) {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	dir, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for _, name := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(dir)
		if err != nil {
			return -1, err
		}
		dir = next
	}
	fd, err := unix.Openat(dir, parts[len(parts)-1], flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
	unix.Close(dir)
	return fd, err
}

// chownStreamed gives a file that the runner wrote for the host to the kvarn
// user, when that user exists. It changes the open file and not the path. A
// variable so that tests can see which file it changes.
var chownStreamed = func(f *os.File) {
	u, err := user.Lookup("kvarn")
	if err != nil {
		return
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return
	}
	_ = f.Chown(uid, gid)
}
