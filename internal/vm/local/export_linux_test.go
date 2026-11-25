//go:build linux

package local

import "golang.org/x/sys/unix"

// ScanHighestQEMUCIDFromProc is exported for unit tests. It walks procRoot
// (normally "/proc") to find the highest guest vsock CID held by running QEMU
// processes.
var ScanHighestQEMUCIDFromProc = scanHighestQEMUCIDFromProc

// ProcEntry mirrors the unexported procEntry so tests can construct fake
// /proc snapshots without exporting the field-level details into production
// code.
type ProcEntry struct {
	PID  int
	CID  uint32
	Comm string
}

// WalkQEMUProcs is exported for unit tests; it returns one entry per relevant
// /proc/<pid> directory.
func WalkQEMUProcs(procRoot string) []ProcEntry {
	internal := walkQEMUProcs(procRoot)
	out := make([]ProcEntry, len(internal))
	for i, e := range internal {
		out[i] = ProcEntry{PID: e.pid, CID: e.cid, Comm: e.comm}
	}
	return out
}

// HighestCID exposes the unexported highestCID helper.
func HighestCID(entries []ProcEntry) uint32 {
	internal := make([]procEntry, len(entries))
	for i, e := range entries {
		internal[i] = procEntry{pid: e.PID, cid: e.CID, comm: e.Comm}
	}
	return highestCID(internal)
}

// StartWithDeathSignal is exported for unit tests. It starts a command that
// the kernel kills when this process exits.
var StartWithDeathSignal = startWithDeathSignal

// LockedThreadTID returns the ID of the OS thread that QEMU forks from.
func LockedThreadTID() int {
	var tid int
	qemuThread.run(func() { tid = unix.Gettid() })
	return tid
}

// NewProviderWithHighestCID creates a Provider pre-seeded as though highest is
// the largest guest CID currently in use. The next allocateCID() call will
// return highest+1. This makes the seeding arithmetic testable without hitting
// real /proc.
func NewProviderWithHighestCID(highest uint32) *Provider {
	p := &Provider{}
	if highest > 0 {
		p.nextCID.Store(highest - 2)
	}
	return p
}

// AllocateCIDForTest calls the unexported allocateCID and returns the result,
// allowing tests to observe the next CID without starting a real VM.
func (p *Provider) AllocateCIDForTest() uint32 {
	return p.allocateCID()
}
