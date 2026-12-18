package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/aholstenson/kvarn/internal/config/atomicfile"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
)

// caMinRemaining is how long the saved proxy CA must stay valid for Resume to
// keep it. A resumed session can stay active for hours, and a CA that expires
// in that time makes every TLS connection in the guest fail, so a CA close to
// its end is replaced and the caller installs the new one.
const caMinRemaining = 12 * time.Hour

// The files of a snapshot directory. The manifest is written last, so a
// directory without one is a suspend that did not complete and is never
// resumed.
//
// Each provider uses its own names for the state and the disk, because the
// formats differ: Virtualization.framework writes an encrypted save file and
// boots a raw disk, QEMU writes a migration stream and runs a qcow2 overlay.
// The seed, the NVRAM (OVMF variables on QEMU) and the CA are common.
const (
	snapshotManifestFile  = "manifest.json"
	snapshotStateFile     = "state.vzvmsave"
	snapshotDiskFile      = "disk.img"
	snapshotQEMUStateFile = "state.qemu"
	snapshotQEMUDiskFile  = "disk.qcow2"
	snapshotSeedFile      = "seed.iso"
	snapshotNVRAMFile     = "nvram"
	snapshotCACertFile    = "ca.crt"
	snapshotCAKeyFile     = "ca.key"
)

// snapshotFiles lists every file a snapshot can hold, for cleanup.
var snapshotFiles = []string{
	snapshotManifestFile,
	snapshotStateFile,
	snapshotDiskFile,
	snapshotQEMUStateFile,
	snapshotQEMUDiskFile,
	snapshotSeedFile,
	snapshotNVRAMFile,
	snapshotCACertFile,
	snapshotCAKeyFile,
}

// snapshotFormat is the version of the manifest layout. Resume refuses any
// other version, so a change that an older reader cannot handle must
// increment it.
//
// The QEMU fields did not change the format: they are optional, a manifest
// without them reads as before, and a snapshot never leaves the host that
// made it, so no older reader ever sees a QEMU manifest.
const snapshotFormat = 1

// machineSpec is everything that decides the hardware the guest sees. A
// restore needs a configuration that matches the saved one, so a snapshot
// stores this and Resume builds the VM from it instead of from new options.
type machineSpec struct {
	CPUs          uint   `json:"cpus"`
	MemoryBytes   uint64 `json:"memory_bytes"`
	DiskSizeBytes int64  `json:"disk_size_bytes"`

	// MAC is the guest NIC address. The guest kernel holds it in memory, and
	// the gateway's neighbour cache learns it again from the guest, so it must
	// not change across a restore.
	MAC string `json:"mac"`

	// MachineID is the opaque generic machine identifier. A restore fails
	// with "invalid argument" unless it is the one the VM was saved with.
	// Empty when the host could not make one, which makes the VM unsavable.
	MachineID []byte `json:"machine_id,omitempty"`

	// VsockPort is the port the runner dials on the host.
	VsockPort uint32 `json:"vsock_port"`

	// The cache ports were written into the guest configuration at boot, so
	// the host must serve the caches on the same ports after a restore.
	ImageCachePort uint16 `json:"image_cache_port,omitempty"`
	NixCachePort   uint16 `json:"nix_cache_port,omitempty"`

	// GitPort is the port of the git endpoint. The guest's git remote names
	// it, so a restore serves the endpoint on the same port. Zero when the VM
	// booted without one.
	GitPort uint16 `json:"git_port,omitempty"`

	// QEMU holds what only a QEMU VM needs for a restore. It is nil for a
	// Virtualization.framework VM.
	QEMU *qemuSpec `json:"qemu,omitempty"`
}

// qemuSpec is the part of the hardware of a QEMU VM that the command line
// sets. A migration stream loads only into a VM with the same machine type,
// devices, firmware and RAM sizes, so Resume starts QEMU from these values
// and never from the current defaults of the host.
type qemuSpec struct {
	// Version is the QEMU that ran the VM. An older QEMU cannot load the
	// stream of a newer one.
	Version qemuVersion `json:"version"`

	// MachineType is the versioned machine type, for example "pc-q35-8.2".
	// The "q35" alias moves to a new machine type with each QEMU release,
	// so the alias is resolved when the VM starts. Empty when that failed,
	// which makes the VM unsavable.
	MachineType string `json:"machine_type,omitempty"`

	// GuestCID is the vsock context ID of the guest. The guest kernel holds
	// it, and the runner bridge admits connections only from it.
	GuestCID uint32 `json:"guest_cid"`

	// FirmwareCode is the OVMF code image. Its contents are part of the
	// migration stream as a ROM, so the file must still have the same size.
	FirmwareCode     string `json:"firmware_code"`
	FirmwareCodeSize int64  `json:"firmware_code_size"`

	// BackingImage is the base image under the qcow2 overlay. The overlay
	// holds only the blocks the guest wrote, so the base must still be the
	// same file: size and modification time detect a rebuilt image.
	BackingImage   string    `json:"backing_image"`
	BackingSize    int64     `json:"backing_size"`
	BackingModTime time.Time `json:"backing_mod_time"`
}

// snapshotManifest describes a suspended VM.
type snapshotManifest struct {
	Format int    `json:"format"`
	Arch   string `json:"arch"`
	// OS is the host OS that made the snapshot. Empty in manifests that
	// macOS wrote before the field existed.
	OS          string      `json:"os,omitempty"`
	ID          string      `json:"id"`
	Token       string      `json:"token"`
	SuspendedAt time.Time   `json:"suspended_at"`
	Spec        machineSpec `json:"spec"`
}

// prepareSnapshotDir creates dir for a new snapshot, or accepts it when it
// exists and is empty. It refuses the temp directory and names the startup
// sweep matches, because the sweep would delete the snapshot.
func prepareSnapshotDir(dir string) error {
	if dir == "" {
		return errors.New("snapshot directory is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve snapshot directory: %w", err)
	}
	if tmp, err := filepath.Abs(os.TempDir()); err == nil && abs == tmp {
		return errors.New("snapshot directory must not be the temp directory")
	}
	if sweptName(filepath.Base(abs)) {
		return fmt.Errorf("snapshot directory name %q matches the stale VM file sweep", filepath.Base(abs))
	}

	if err := os.MkdirAll(abs, 0o700); err != nil {
		return fmt.Errorf("create snapshot directory: %w", err)
	}
	if err := os.Chmod(abs, 0o700); err != nil {
		return fmt.Errorf("restrict snapshot directory: %w", err)
	}
	f, err := os.Open(abs)
	if err != nil {
		return fmt.Errorf("open snapshot directory: %w", err)
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); !errors.Is(err, io.EOF) {
		if err != nil {
			return fmt.Errorf("read snapshot directory: %w", err)
		}
		return fmt.Errorf("snapshot directory %s is not empty", abs)
	}
	return nil
}

// writeSnapshotManifest writes the manifest atomically. It is the last step
// of a suspend, so its presence marks a complete snapshot.
func writeSnapshotManifest(dir string, m snapshotManifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encode snapshot manifest: %w", err)
	}
	if err := atomicfile.Write(filepath.Join(dir, snapshotManifestFile), data, 0o600); err != nil {
		return fmt.Errorf("write snapshot manifest: %w", err)
	}
	return nil
}

// readSnapshotManifest reads and checks the manifest of dir. A snapshot from
// another format or CPU architecture cannot be restored here.
func readSnapshotManifest(dir string) (snapshotManifest, error) {
	var m snapshotManifest
	data, err := os.ReadFile(filepath.Join(dir, snapshotManifestFile))
	if err != nil {
		return m, fmt.Errorf("read snapshot manifest: %w", err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("decode snapshot manifest: %w", err)
	}
	if m.Format != snapshotFormat {
		return m, fmt.Errorf("snapshot format %d is not supported (want %d)", m.Format, snapshotFormat)
	}
	if m.Arch != runtime.GOARCH {
		return m, fmt.Errorf("snapshot was made on %s, this host is %s", m.Arch, runtime.GOARCH)
	}
	if m.OS != "" && m.OS != runtime.GOOS {
		return m, fmt.Errorf("snapshot was made on %s, this host is %s", m.OS, runtime.GOOS)
	}
	if m.ID == "" || m.Spec.CPUs == 0 || m.Spec.MemoryBytes == 0 || m.Spec.MAC == "" || m.Spec.VsockPort == 0 {
		return m, errors.New("snapshot manifest is incomplete")
	}
	return m, nil
}

// removeSnapshot deletes the snapshot files of dir, then dir itself when
// nothing else is in it. It removes only the names a snapshot uses, so a
// wrong dir costs nothing that belongs to someone else.
func removeSnapshot(dir string) error {
	var errs []error
	// The manifest goes first, so an interrupted removal never leaves a
	// manifest that points at missing files.
	for _, name := range snapshotFiles {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	// This fails when the caller keeps other files in dir, which is its
	// right: those files stay, and so does dir.
	_ = os.Remove(dir)
	return errors.Join(errs...)
}

// writeSnapshotCA saves the proxy CA next to the snapshot. Both files are
// private: the key signs certificates the guest trusts for any host.
func writeSnapshotCA(dir string, ca *egressproxy.CA) error {
	keyPEM, err := ca.KeyPEM()
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(dir, snapshotCACertFile), ca.CertPEM(), 0o600); err != nil {
		return fmt.Errorf("write proxy CA certificate: %w", err)
	}
	if err := atomicfile.Write(filepath.Join(dir, snapshotCAKeyFile), keyPEM, 0o600); err != nil {
		return fmt.Errorf("write proxy CA key: %w", err)
	}
	return nil
}

// loadSnapshotCA reads the proxy CA of a snapshot.
func loadSnapshotCA(dir string) (*egressproxy.CA, error) {
	certPEM, err := os.ReadFile(filepath.Join(dir, snapshotCACertFile))
	if err != nil {
		return nil, fmt.Errorf("read proxy CA certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, snapshotCAKeyFile))
	if err != nil {
		return nil, fmt.Errorf("read proxy CA key: %w", err)
	}
	ca, err := egressproxy.LoadCA(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load proxy CA: %w", err)
	}
	return ca, nil
}

// resumeCA returns the CA a resumed VM uses: the saved one, or a new one when
// the saved one expires within caMinRemaining. The caller installs a new CA
// in the guest.
func resumeCA(dir string, log *slog.Logger) (*egressproxy.CA, error) {
	ca, err := loadSnapshotCA(dir)
	if err != nil {
		return nil, err
	}
	if time.Until(ca.NotAfter()) >= caMinRemaining {
		return ca, nil
	}
	log.Info("saved proxy CA is close to its expiry; replacing it", "notAfter", ca.NotAfter())
	ca, err = egressproxy.GenerateCA()
	if err != nil {
		return nil, fmt.Errorf("generate proxy CA: %w", err)
	}
	return ca, nil
}

// syncFile flushes a file to stable storage. The disk is written through the
// host page cache, so this is what puts every block the guest wrote before
// the stop on disk before the file moves into the snapshot.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	return nil
}
