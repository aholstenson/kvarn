package vm

import (
	"context"
	"errors"
)

// ErrSnapshotUnsupported tells that this host or this VM cannot save or
// restore memory state: the provider has no snapshot support, the CPU
// architecture or OS version is too old, or the VM's device set cannot be
// saved. Errors that wrap it give the reason. A caller that receives it must
// use a cold start from its own checkpoint instead.
var ErrSnapshotUnsupported = errors.New("memory snapshots are not supported")

// ErrDestroyedDuringSuspend tells that Suspend failed after the point where
// it stops the VM. The VM is gone and the snapshot directory is not usable.
// Any other error from Suspend leaves the VM running as before.
var ErrDestroyedDuringSuspend = errors.New("vm destroyed during suspend")

// Pauser is an optional Provider capability: it stops and restarts the
// virtual CPUs of a running VM. A paused VM keeps its memory, its devices and
// its runner connection, but runs no guest code. Callers type-assert a
// Provider to Pauser and treat a provider without it as unable to pause.
type Pauser interface {
	// Pause stops the vCPUs of the VM. Pausing a paused VM is not an error.
	Pause(ctx context.Context, id string) error

	// Unpause starts the vCPUs of a paused VM again. Unpausing a running VM
	// is not an error.
	Unpause(ctx context.Context, id string) error
}

// Suspender is an optional Provider capability: it writes a running VM to a
// directory, with its memory, and later starts it again from there with all
// guest processes as they were. Callers type-assert a Provider to Suspender.
//
// A snapshot is an optimization. Resume can fail (for example after an OS
// update on the host), so a caller must always be able to start the work
// again from a fresh VM.
type Suspender interface {
	// Suspend saves the VM with this id into dir and destroys the live VM
	// and its host-side network. dir must be on durable storage that the
	// caller owns, never os.TempDir(): the provider removes stale VM files
	// from the temp directory at startup. dir must not exist or must be
	// empty; Suspend creates it with mode 0700.
	//
	// The caller must make sure that no runner command is in flight, and
	// should stop serving the RunnerConn listener: it closes with the VM.
	//
	// On an error that wraps ErrSnapshotUnsupported, or any other error that
	// does not wrap ErrDestroyedDuringSuspend, the VM continues to run
	// unchanged.
	Suspend(ctx context.Context, id string, dir string) error

	// Resume starts the VM saved in dir. The returned VM has the same ID and
	// Token as the suspended VM. The returned RunnerConn is new: every vsock
	// connection is reset by a restore, so the runner in the guest dials
	// again, on the same port, and registers again with its reconnect
	// credential. Serve the new listener the same way as after Create.
	//
	// When VM.ProxyCAPEM differs from the CA installed at boot, the caller
	// must install it in the guest again (sandbox.InstallProxyCA). This
	// happens when the saved CA is near its expiry.
	//
	// On success Resume removes the snapshot from dir, because the guest
	// continues from it and the saved state is then stale. On failure dir
	// is left as it was.
	Resume(ctx context.Context, dir string, opts ResumeOpts) (*VM, *RunnerConn, error)
}

// ResumeOpts holds what Resume cannot read from the snapshot directory:
// callbacks, handlers and secrets that exist only in the running
// orchestrator. Pass the same values that CreateOpts held for the VM.
type ResumeOpts struct {
	// OnConsoleOutput is called with serial console chunks; nil discards
	// them.
	OnConsoleOutput func(output string)

	// Network configures the host side of the VM network again. The
	// allowlist, host aliases, secret injector, cache handlers and git
	// handler come from here. The ports do not: the guest was configured
	// with the ports it booted with, so the provider binds the handlers on
	// the saved ports.
	Network NetworkConfig
}
