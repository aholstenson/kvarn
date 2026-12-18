//go:build linux

package runner

import (
	"errors"

	"golang.org/x/sys/unix"
)

// openNoFollow opens path, which checkStreamPath accepted, so that a symlink
// in any component makes the open fail. openat2 checks every component in
// the kernel in one call; a kernel older than 5.6 does not have it, and then
// the component walk does the same check.
func openNoFollow(path string, flags int, perm uint32) (int, error) {
	how := unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	}
	// openat2 refuses a mode without O_CREAT.
	if flags&unix.O_CREAT != 0 {
		how.Mode = uint64(perm)
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &how)
	if errors.Is(err, unix.ENOSYS) {
		return openWalk(path, flags, perm)
	}
	return fd, err
}
