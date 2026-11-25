//go:build darwin && !arm64

package local

import (
	"fmt"

	"github.com/Code-Hex/vz/v3"
	"github.com/aholstenson/kvarn/internal/vm"
)

// errNoSnapshotArch is why snapshots fail on an Intel Mac:
// Virtualization.framework saves and restores VM state only on Apple silicon.
var errNoSnapshotArch = fmt.Errorf("%w: Virtualization.framework saves VM state only on Apple silicon", vm.ErrSnapshotUnsupported)

func snapshotSupport(*vz.VirtualMachineConfiguration) error { return errNoSnapshotArch }

func saveMachineState(*vz.VirtualMachine, string) error { return errNoSnapshotArch }

func restoreMachineState(*vz.VirtualMachine, string) error { return errNoSnapshotArch }
