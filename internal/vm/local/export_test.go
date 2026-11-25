package local

import (
	"context"
	"runtime"

	"github.com/aholstenson/kvarn/internal/vm/local/vmtable"
)

// SweepLegacyVMFiles is exported for unit tests. It removes the VM temp files
// that an older kvarn version left directly in a directory.
var SweepLegacyVMFiles = sweepLegacyVMFiles

// ReadCIDFromCmdline is exported for unit tests. It parses a single
// /proc/<pid>/cmdline file and returns the vhost-vsock-pci guest-cid value.
var ReadCIDFromCmdline = readCIDFromCmdline

// CheckSocketPath is exported for unit tests.
var CheckSocketPath = checkSocketPath

// ReapRunDir and ReapLegacyTable are exported for unit tests against a fake
// /proc tree and a recording terminate function.
var (
	ReapRunDir      = reapRunDir
	ReapLegacyTable = reapLegacyTable
)

// OrphanVerdict reads the state of the PID of e from procRoot and tells
// whether the reaper would stop it.
func OrphanVerdict(e vmtable.Entry, procRoot string) (bool, string) {
	return orphanVerdict(e, readProcState(procRoot, e.PID))
}

// LockedThread runs functions on one locked OS thread, for unit tests.
type LockedThread struct{ t lockedThread }

func (l *LockedThread) Run(fn func()) { l.t.run(fn) }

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

// The QEMU types and pure functions, exported for unit tests.
type (
	QEMUVersion = qemuVersion
	QEMUSpec    = qemuSpec
	QEMULaunch  = qemuLaunch
	QEMUMachine = qemuMachine
	MachineSpec = machineSpec
)

var (
	QEMUArgs           = qemuArgs
	MigrationURIs      = migrationURIs
	ParseQEMUVersion   = parseQEMUVersion
	CheckQEMUSnapshot  = checkQEMUSnapshot
	ResolveMachineType = resolveMachineType
)

// SnapshotSpecRoundTrip writes a manifest with spec to dir, as the given OS,
// and returns the spec that reads back.
func SnapshotSpecRoundTrip(dir, goos string, spec MachineSpec) (MachineSpec, error) {
	err := writeSnapshotManifest(dir, snapshotManifest{
		Format: snapshotFormat,
		Arch:   runtime.GOARCH,
		OS:     goos,
		ID:     "local-1",
		Spec:   spec,
	})
	if err != nil {
		return MachineSpec{}, err
	}
	m, err := readSnapshotManifest(dir)
	return m.Spec, err
}

// QMPSession is a QMP client session, for unit tests against a fake server.
type QMPSession struct{ c *qmpClient }

// DialQMP opens a QMP session on the socket at path.
func DialQMP(ctx context.Context, path string) (*QMPSession, error) {
	c, err := dialQMP(ctx, path)
	if err != nil {
		return nil, err
	}
	return &QMPSession{c: c}, nil
}

func (s *QMPSession) Close() error { return s.c.Close() }

func (s *QMPSession) Execute(ctx context.Context, cmd string, args, result any) error {
	return s.c.execute(ctx, cmd, args, result)
}

func (s *QMPSession) Pause(ctx context.Context) error   { return s.c.pause(ctx) }
func (s *QMPSession) Unpause(ctx context.Context) error { return s.c.unpause(ctx) }
func (s *QMPSession) Quit(ctx context.Context) error    { return s.c.quit(ctx) }

func (s *QMPSession) SaveState(ctx context.Context, uri string) error {
	return s.c.saveState(ctx, uri)
}

func (s *QMPSession) LoadState(ctx context.Context, uri string) error {
	return s.c.loadState(ctx, uri)
}

func (s *QMPSession) Version(ctx context.Context) (QEMUVersion, error) { return s.c.version(ctx) }

func (s *QMPSession) MachineType(ctx context.Context, alias string) (string, error) {
	return s.c.machineType(ctx, alias)
}
