package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/aholstenson/kvarn/internal/config/atomicfile"
)

// The files of a snapshot directory. The manifest is written last, so a
// directory without one is a suspend that did not complete and is never
// resumed.
const (
	snapshotManifestFile = "manifest.json"
	snapshotStateFile    = "state.vzvmsave"
	snapshotDiskFile     = "disk.img"
	snapshotSeedFile     = "seed.iso"
	snapshotNVRAMFile    = "nvram"
	snapshotCACertFile   = "ca.crt"
	snapshotCAKeyFile    = "ca.key"
)

// snapshotFiles lists every file a snapshot can hold, for cleanup.
var snapshotFiles = []string{
	snapshotManifestFile,
	snapshotStateFile,
	snapshotDiskFile,
	snapshotSeedFile,
	snapshotNVRAMFile,
	snapshotCACertFile,
	snapshotCAKeyFile,
}

// snapshotFormat is the version of the manifest layout. Resume refuses any
// other version, so a change that an older reader cannot handle must
// increment it.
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
}

// snapshotManifest describes a suspended VM.
type snapshotManifest struct {
	Format      int         `json:"format"`
	Arch        string      `json:"arch"`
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
	for _, pattern := range vmTempGlobs {
		if ok, _ := filepath.Match(pattern, filepath.Base(abs)); ok {
			return fmt.Errorf("snapshot directory name %q matches the stale VM file sweep", filepath.Base(abs))
		}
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
