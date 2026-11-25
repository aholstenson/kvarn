//go:build linux

package local

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// vhostVsockSetGuestCID is VHOST_VSOCK_SET_GUEST_CID from
// <linux/vhost.h>: _IOW(VHOST_VIRTIO, 0x60, __u64).
const vhostVsockSetGuestCID = 0x4008af60

// guestCIDFree reports whether no VM on this host holds the vsock CID. It
// asks the kernel directly: it claims the CID on a new vhost-vsock handle,
// which fails with EADDRINUSE when the CID is taken, and closing the handle
// gives the CID back at once. This also sees VMs that other tools started.
func guestCIDFree(cid uint32) (bool, error) {
	f, err := os.OpenFile("/dev/vhost-vsock", os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	v := uint64(cid)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), vhostVsockSetGuestCID, uintptr(unsafe.Pointer(&v)))
	switch errno {
	case 0:
		return true, nil
	case unix.EADDRINUSE:
		return false, nil
	default:
		return false, fmt.Errorf("set guest CID: %w", errno)
	}
}
