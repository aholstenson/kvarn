//go:build darwin && arm64

package local

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Code-Hex/vz/v3"
	"github.com/aholstenson/kvarn/internal/vm"
	"golang.org/x/sys/unix"
)

// minSnapshotMacOS is the first macOS release that saves and restores VM
// state.
const minSnapshotMacOS = 14

// snapshotSupport reports whether this host can save and restore a VM with
// config. A nil config checks only the host. The OS version is checked first
// and on its own, because vz raises an Objective-C exception, not an error,
// when the validation runs on an older macOS.
func snapshotSupport(config *vz.VirtualMachineConfiguration) error {
	major, err := macOSMajor()
	if err != nil {
		return fmt.Errorf("%w: %v", vm.ErrSnapshotUnsupported, err)
	}
	if major < minSnapshotMacOS {
		return fmt.Errorf("%w: macOS %d is older than %d", vm.ErrSnapshotUnsupported, major, minSnapshotMacOS)
	}
	if config == nil {
		return nil
	}
	ok, err := config.ValidateSaveRestoreSupport()
	if err != nil {
		return fmt.Errorf("%w: %v", vm.ErrSnapshotUnsupported, err)
	}
	if !ok {
		return fmt.Errorf("%w: the VM configuration cannot be saved", vm.ErrSnapshotUnsupported)
	}
	return nil
}

func saveMachineState(machine *vz.VirtualMachine, path string) error {
	return machine.SaveMachineStateToPath(path)
}

func restoreMachineState(machine *vz.VirtualMachine, path string) error {
	return machine.RestoreMachineStateFromURL(path)
}

// macOSMajor returns the major version of the running macOS.
func macOSMajor() (int, error) {
	v, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return 0, fmt.Errorf("read macOS version: %w", err)
	}
	major, _, _ := strings.Cut(v, ".")
	n, err := strconv.Atoi(major)
	if err != nil {
		return 0, fmt.Errorf("parse macOS version %q: %w", v, err)
	}
	return n, nil
}
