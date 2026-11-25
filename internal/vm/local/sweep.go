package local

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aholstenson/kvarn/internal/vm/local/vmtable"
)

// A run directory holds every temp file of the VMs that one Provider runs.
// Many kvarn processes can run on one host at the same time (an orchestrator
// and some "kvarn local" commands, for example), and each one must clean up
// after a dead process without touching the VMs of a live one. The run
// directory makes this possible: its owner holds an exclusive flock on the
// directory for as long as the process lives, and the kernel releases that
// lock when the process exits, also on a crash. A startup sweep that can take
// the lock knows that the owner is dead.
//
// systemd-tmpfiles skips a directory that has a BSD lock on it, together with
// everything below it, so its age-based cleanup of the temp directory also
// leaves a live run directory alone.
//
// The cleanup matters more than it looks. A crash leaves the disks of its VMs
// behind (a qcow2 overlay on Linux, an APFS clone on macOS) with every block
// those VMs wrote. Those disks are on the filesystem that the admission pool
// is sized from, so without the sweep a host that restarts under load loses
// the space it needs to admit the jobs it just put back in the queue.
const (
	// runDirPrefix starts the name of each run directory in the temp
	// directory: kvarn-run-<pid>-<random>. The PID is only for a person who
	// reads the directory list; the lock is what tells if the owner lives.
	runDirPrefix = "kvarn-run-"

	// runDirStagingPrefix starts the name of a run directory before it is
	// locked. A sweep that ran between the mkdir and the flock would find the
	// directory unlocked and remove it, so a new directory gets a name that
	// the sweep does not match, and gets its final name only after the lock.
	runDirStagingPrefix = "kvarn-new-"

	// runDirTableFile is the VM table in a run directory. Only the Linux
	// provider writes it, because only QEMU VMs are processes of their own.
	// No VM lives through a reboot, so the temp directory has the correct
	// lifetime for it.
	runDirTableFile = "vms.json"
)

// stagingMaxAge is the age after which an unlocked staging directory is
// left over from a process that stopped between its mkdir and its rename.
// A process that starts now stays in that state for microseconds.
const stagingMaxAge = time.Minute

// linuxSocketPathMax is the longest path a Linux unix socket can bind:
// sun_path holds 108 bytes, and the last one is the terminating NUL.
const linuxSocketPathMax = 107

// checkSocketPath returns an error when path is too long for a Linux unix
// socket. QEMU fails on such a path with a message that does not name the
// cause.
func checkSocketPath(path string) error {
	if len(path) > linuxSocketPathMax {
		return fmt.Errorf("QMP socket path %q is %d bytes, but a unix socket path can have at most %d; set TMPDIR to a shorter directory", path, len(path), linuxSocketPathMax)
	}
	return nil
}

// legacyTempGlobs match the VM temp files that kvarn versions without run
// directories put directly in the temp directory. The disk file had a fixed
// prefix and the seed ISO, QMP socket and NVRAM store had its name plus a
// suffix, so two patterns cover all of them.
var legacyTempGlobs = []string{
	"kvarn-disk-*",
	"kvarn-ovmf-vars-*",
}

// sweptName reports whether the startup cleanup removes an entry of the temp
// directory with this name. A snapshot directory must not have such a name.
func sweptName(name string) bool {
	if strings.HasPrefix(name, runDirPrefix) || strings.HasPrefix(name, runDirStagingPrefix) {
		return true
	}
	for _, pattern := range legacyTempGlobs {
		if ok, _ := filepath.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

// sweepLegacyVMFiles removes the VM temp files that an older kvarn version
// left directly in dir. No current version puts a file there, so everything
// this matches is from an older version. An older and a newer version that
// run side by side on one host are not supported: this deletes the disks of
// the VMs that the older version runs.
func sweepLegacyVMFiles(dir string) {
	removed := 0
	var bytes int64
	for _, pattern := range legacyTempGlobs {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			// The patterns are constants, so this cannot occur.
			slog.Warn("vm temp sweep pattern failed", "pattern", pattern, "error", err)
			continue
		}
		for _, path := range matches {
			if info, err := os.Lstat(path); err == nil {
				bytes += info.Size()
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				slog.Warn("could not remove stale vm temp file", "path", path, "error", err)
				continue
			}
			removed++
		}
	}
	if removed > 0 {
		slog.Info("swept VM temp files of an older kvarn version", "count", removed, "bytes", bytes)
	}
}

// reapLegacyTable stops the QEMU processes that the host-wide VM table of an
// older kvarn version names, removes the files of each entry and then the
// table. Like sweepLegacyVMFiles, it does not support an older version that
// still runs.
func reapLegacyTable(path, procRoot string, terminate func(pid int)) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return
	}
	table, err := vmtable.Open(path)
	if err != nil {
		slog.Warn("could not read the VM table of an older kvarn version", "path", path, "error", err)
	} else {
		reapTable(table, procRoot, terminate)
		for _, e := range table.List() {
			for _, p := range []string{e.TmpDisk, e.TmpSeed, e.TmpVars, e.QMPSock} {
				if p != "" {
					_ = os.Remove(p)
				}
			}
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("could not remove the VM table of an older kvarn version", "path", path, "error", err)
	}
}

// reapRunDir stops the QEMU processes that the VM table in the run directory
// of an exited process names. The caller removes the directory after.
func reapRunDir(dir, procRoot string, terminate func(pid int)) {
	table, err := vmtable.Open(filepath.Join(dir, runDirTableFile))
	if err != nil {
		slog.Warn("could not read the VM table of an exited process", "dir", dir, "error", err)
		return
	}
	reapTable(table, procRoot, terminate)
}

// reapTable calls terminate for each entry of table whose QEMU still runs.
func reapTable(table *vmtable.Store, procRoot string, terminate func(pid int)) {
	for _, e := range table.List() {
		stop, reason := orphanVerdict(e, readProcState(procRoot, e.PID))
		if !stop {
			slog.Debug("left an orphan VM entry alone", "vm", e.ID, "pid", e.PID, "cid", e.CID, "reason", reason)
			continue
		}
		terminate(e.PID)
		slog.Warn("stopped an orphan VM of an exited process", "vm", e.ID, "pid", e.PID, "cid", e.CID)
	}
}

// procState is what /proc tells about one PID.
type procState struct {
	alive bool
	comm  string
	// cid is the vsock guest CID on the QEMU command line, or 0.
	cid uint32
}

// readProcState reads the state of pid from procRoot, which is "/proc"
// except in tests. A PID that cannot be read counts as gone.
func readProcState(procRoot string, pid int) procState {
	if pid <= 0 {
		return procState{}
	}
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	comm, err := os.ReadFile(filepath.Join(dir, "comm"))
	if err != nil {
		return procState{}
	}
	return procState{
		alive: true,
		comm:  strings.TrimRight(string(comm), "\n"),
		cid:   readCIDFromCmdline(filepath.Join(dir, "cmdline")),
	}
}

// orphanVerdict decides whether the process with the PID of a table entry is
// still the QEMU that the entry recorded. The kernel gives a free PID to new
// processes, so a live PID is not enough: the comm must still be the one of
// QEMU, and the guest CID on the command line must be the recorded one. Only
// then is it safe to send a signal.
func orphanVerdict(e vmtable.Entry, st procState) (stop bool, reason string) {
	switch {
	case !st.alive:
		return false, "the process has exited"
	case !isQEMUComm(st.comm) || (e.Comm != "" && st.comm != e.Comm):
		return false, "the PID belongs to another program now"
	case e.CID <= 2 || st.cid != e.CID:
		return false, "the PID belongs to another VM now"
	default:
		return true, ""
	}
}

// isQEMUComm reports whether comm looks like a QEMU process. Linux truncates
// /proc/<pid>/comm to 15 bytes so "qemu-system-x86_64" appears as
// "qemu-system-x86"; matching by the stable "qemu-system" prefix works for
// both x86_64 and aarch64 builds.
func isQEMUComm(comm string) bool {
	return strings.HasPrefix(comm, "qemu-system")
}

// readCIDFromCmdline reads a /proc/<pid>/cmdline file and returns the
// vhost-vsock-pci guest-cid value if present, or 0 otherwise.
func readCIDFromCmdline(cmdlinePath string) uint32 {
	data, err := os.ReadFile(cmdlinePath)
	if err != nil {
		return 0
	}
	// /proc/<pid>/cmdline separates argv elements with NUL bytes.
	for _, arg := range strings.Split(string(data), "\x00") {
		if !strings.HasPrefix(arg, "vhost-vsock-pci,") {
			continue
		}
		for _, part := range strings.Split(arg, ",") {
			if strings.HasPrefix(part, "guest-cid=") {
				val, err := strconv.ParseUint(strings.TrimPrefix(part, "guest-cid="), 10, 32)
				if err == nil {
					return uint32(val)
				}
			}
		}
	}
	return 0
}
