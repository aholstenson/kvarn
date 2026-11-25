package local

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aholstenson/kvarn/internal/vm"
)

// This file holds the parts of the QEMU provider that do not need Linux: the
// command line, the choice of migration transport and the checks a snapshot
// must pass before QEMU starts. They are pure functions, so their tests run
// on every host.

// qemuMachineAlias is the machine type the QEMU provider asks for at create.
const qemuMachineAlias = "q35"

// qemuVersion is a QEMU release number.
type qemuVersion struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
	Micro int `json:"micro"`
}

func (v qemuVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Micro)
}

// IsZero reports whether the version is unknown.
func (v qemuVersion) IsZero() bool { return v == qemuVersion{} }

// less reports whether v is an older release than o.
func (v qemuVersion) less(o qemuVersion) bool {
	if v.Major != o.Major {
		return v.Major < o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor < o.Minor
	}
	return v.Micro < o.Micro
}

// qemuFileMigration is the first release with the "file:" migration
// transport. Older releases write the stream through a shell pipeline.
var qemuFileMigration = qemuVersion{Major: 8, Minor: 2}

var qemuVersionPattern = regexp.MustCompile(`version (\d+)\.(\d+)(?:\.(\d+))?`)

// parseQEMUVersion reads the version from the output of
// "qemu-system-x86_64 --version", for example
// "QEMU emulator version 8.2.2 (Debian 1:8.2.2+ds-0ubuntu1)".
func parseQEMUVersion(out string) (qemuVersion, error) {
	m := qemuVersionPattern.FindStringSubmatch(out)
	if m == nil {
		return qemuVersion{}, fmt.Errorf("no QEMU version in %q", strings.TrimSpace(out))
	}
	var v qemuVersion
	v.Major, _ = strconv.Atoi(m[1])
	v.Minor, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		v.Micro, _ = strconv.Atoi(m[3])
	}
	return v, nil
}

// migrationURIs returns the URIs that write the migration stream to path
// and read it back. The stream format does not depend on the transport, so
// the QEMU that loads a snapshot can use another transport than the one that
// wrote it.
//
// "file:" lets QEMU open the file itself. Before 8.2, and for a path that
// QEMU would split at a comma, the stream goes through cat in a shell. QEMU
// waits for that cat to exit before it reports the migration complete.
func migrationURIs(v qemuVersion, path string) (out, in string) {
	if !v.less(qemuFileMigration) && !strings.Contains(path, ",") {
		return "file:" + path, "file:" + path
	}
	q := shellQuote(path)
	return "exec:cat > " + q, "exec:cat " + q
}

// shellQuote quotes s for /bin/sh, which runs the command of an exec:
// migration URI.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// qemuOptValue escapes a value for a QEMU option list, where a comma
// separates options and two commas stand for one.
func qemuOptValue(s string) string {
	return strings.ReplaceAll(s, ",", ",,")
}

// qemuLaunch is what a QEMU command line is made from.
type qemuLaunch struct {
	Spec machineSpec

	// MachineType is the -machine value: the alias at create, the saved
	// versioned type at resume.
	MachineType string

	Disk    string
	Seed    string
	Vars    string
	QMPSock string

	// Incoming starts the VM paused and waiting for a migration stream
	// that a later migrate-incoming command names.
	Incoming bool
}

// qemuArgs builds the QEMU command line. Create and Resume both use it,
// because a migration stream loads only into a VM with the same devices in
// the same order.
//
// The network device reads frames from file descriptor 3, the first entry of
// exec.Cmd.ExtraFiles.
func qemuArgs(l qemuLaunch) []string {
	q := l.Spec.QEMU
	if q == nil {
		q = &qemuSpec{}
	}
	args := []string{
		"-enable-kvm",
		"-machine", l.MachineType,
		"-cpu", "host",
		"-smp", strconv.FormatUint(uint64(l.Spec.CPUs), 10),
		"-m", strconv.FormatUint(l.Spec.MemoryBytes/(1024*1024), 10),
		"-nographic",
		"-no-reboot",
		"-drive", "if=pflash,format=raw,unit=0,readonly=on,file=" + qemuOptValue(q.FirmwareCode),
		"-drive", "if=pflash,format=raw,unit=1,file=" + qemuOptValue(l.Vars),
		"-drive", "file=" + qemuOptValue(l.Disk) + ",format=qcow2,if=virtio,cache=writeback",
		"-drive", "file=" + qemuOptValue(l.Seed) + ",format=raw,if=virtio,media=cdrom,readonly=on",
		// The orphan reaper finds the CID of a QEMU process by this exact
		// "vhost-vsock-pci,guest-cid=" prefix in its command line.
		"-device", fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", q.GuestCID),
		"-netdev", "stream,id=net0,addr.type=fd,addr.str=3",
		"-device", "virtio-net-pci,netdev=net0,mac=" + l.Spec.MAC,
		"-qmp", "unix:" + qemuOptValue(l.QMPSock) + ",server,nowait",
	}
	if l.Incoming {
		// -S keeps the vCPUs stopped after the load, so the host listens on
		// the vsock port before any guest code runs.
		args = append(args, "-S", "-incoming", "defer")
	}
	return args
}

// checkQEMUSnapshot tells whether this host can load a snapshot with spec,
// before any file is copied or QEMU starts. current is the version of the
// QEMU binary on this host. Every refusal wraps vm.ErrSnapshotUnsupported,
// because the caller can still start the work again from a fresh VM.
func checkQEMUSnapshot(spec machineSpec, current qemuVersion, stat func(string) (os.FileInfo, error)) error {
	q := spec.QEMU
	if q == nil {
		return fmt.Errorf("%w: the snapshot was not made by QEMU", vm.ErrSnapshotUnsupported)
	}
	if q.MachineType == "" || q.GuestCID <= 2 || q.FirmwareCode == "" || q.BackingImage == "" || q.Version.IsZero() {
		return fmt.Errorf("%w: the snapshot does not record the QEMU machine", vm.ErrSnapshotUnsupported)
	}
	if current.less(q.Version) {
		return fmt.Errorf("%w: QEMU %s cannot load a snapshot from QEMU %s", vm.ErrSnapshotUnsupported, current, q.Version)
	}

	fw, err := stat(q.FirmwareCode)
	if err != nil {
		return fmt.Errorf("%w: firmware %s: %v", vm.ErrSnapshotUnsupported, q.FirmwareCode, err)
	}
	if fw.Size() != q.FirmwareCodeSize {
		return fmt.Errorf("%w: firmware %s changed size from %d to %d bytes", vm.ErrSnapshotUnsupported, q.FirmwareCode, q.FirmwareCodeSize, fw.Size())
	}

	base, err := stat(q.BackingImage)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: base image %s is gone", vm.ErrSnapshotUnsupported, q.BackingImage)
	}
	if err != nil {
		return fmt.Errorf("%w: base image %s: %v", vm.ErrSnapshotUnsupported, q.BackingImage, err)
	}
	if base.Size() != q.BackingSize || !base.ModTime().Equal(q.BackingModTime) {
		return fmt.Errorf("%w: base image %s changed after the suspend", vm.ErrSnapshotUnsupported, q.BackingImage)
	}
	return nil
}

// qemuMachine is one entry of the query-machines reply.
type qemuMachine struct {
	Name  string `json:"name"`
	Alias string `json:"alias,omitempty"`
}

// resolveMachineType returns the versioned machine type that alias names in
// machines. A name that is not an alias resolves to itself.
func resolveMachineType(machines []qemuMachine, alias string) (string, error) {
	for _, m := range machines {
		if m.Alias == alias {
			return m.Name, nil
		}
	}
	for _, m := range machines {
		if m.Name == alias {
			return m.Name, nil
		}
	}
	return "", fmt.Errorf("QEMU has no machine type %q", alias)
}

// backingInfo records the identity of the base image under an overlay.
func backingInfo(path string) (size int64, modTime time.Time, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, time.Time{}, err
	}
	return info.Size(), info.ModTime().UTC(), nil
}
