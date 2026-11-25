//go:build linux

package local

import "golang.org/x/sys/unix"

// StartWithDeathSignal is exported for unit tests. It starts a command that
// the kernel kills when this process exits.
var StartWithDeathSignal = startWithDeathSignal

// LockedThreadTID returns the ID of the OS thread that QEMU forks from.
func LockedThreadTID() int {
	var tid int
	qemuThread.run(func() { tid = unix.Gettid() })
	return tid
}
