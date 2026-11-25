package local

// SweepStaleVMFiles is exported for unit tests. It removes VM temp files left
// in a directory by a previous orchestrator.
var SweepStaleVMFiles = sweepStaleVMFiles

// PrepareSnapshotDir is exported for unit tests. It creates or accepts an
// empty directory for a new snapshot.
var PrepareSnapshotDir = prepareSnapshotDir

// RemoveSnapshot is exported for unit tests. It deletes the snapshot files of
// a directory.
var RemoveSnapshot = removeSnapshot

// SnapshotManifestRoundTrip writes a manifest with the given identity to dir
// and reads it back, for unit tests of the manifest checks.
func SnapshotManifestRoundTrip(dir, id, token, arch string, format int) (string, string, error) {
	err := writeSnapshotManifest(dir, snapshotManifest{
		Format: format,
		Arch:   arch,
		ID:     id,
		Token:  token,
		Spec: machineSpec{
			CPUs:        2,
			MemoryBytes: 4 << 30,
			MAC:         "02:00:00:00:00:02",
			MachineID:   []byte{1, 2, 3},
			VsockPort:   1024,
		},
	})
	if err != nil {
		return "", "", err
	}
	m, err := readSnapshotManifest(dir)
	if err != nil {
		return "", "", err
	}
	return m.ID, m.Token, nil
}
