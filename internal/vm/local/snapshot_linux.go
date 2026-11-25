//go:build linux

package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/disk"
	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"
)

// qemuStartTimeout bounds how long Resume waits for a new QEMU to open its
// QMP socket.
const qemuStartTimeout = 10 * time.Second

// Pause stops the vCPUs of the VM.
func (p *Provider) Pause(ctx context.Context, id string) error {
	inst, err := p.lookup(id)
	if err != nil {
		return err
	}
	if err := inst.qmp(ctx, func(c *qmpClient) error { return c.pause(ctx) }); err != nil {
		return fmt.Errorf("pause VM %s: %w", id, err)
	}
	return nil
}

// Unpause starts the vCPUs of a paused VM again.
func (p *Provider) Unpause(ctx context.Context, id string) error {
	inst, err := p.lookup(id)
	if err != nil {
		return err
	}
	if err := inst.qmp(ctx, func(c *qmpClient) error { return c.unpause(ctx) }); err != nil {
		return fmt.Errorf("unpause VM %s: %w", id, err)
	}
	return nil
}

// Suspend saves the VM into dir and destroys it. See vm.Suspender.
//
// The order is what makes a failure safe. QEMU writes the device and memory
// state as a migration stream with the vCPUs stopped. Up to and including the
// sync of that stream, QEMU can still continue the VM, so a failure there
// continues it and returns it to the map. QEMU quits only after the save, and
// the disk moves only after QEMU has exited, when nothing writes to it
// anymore. The manifest is written last, so a snapshot without one is never
// resumed.
func (p *Provider) Suspend(ctx context.Context, id string, dir string) (err error) {
	start := time.Now()
	inst, err := p.take(id)
	if err != nil {
		return err
	}
	log := slog.With("vm", id, "dir", dir)

	// Until QEMU quits, any failure gives the VM back unchanged.
	stopped := false
	wasRunning := false
	defer func() {
		if err == nil || stopped {
			return
		}
		if wasRunning {
			uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			uerr := inst.qmp(uctx, func(c *qmpClient) error { return c.unpause(uctx) })
			cancel()
			if uerr != nil {
				log.Error("could not continue VM after a failed suspend", "error", uerr)
			}
		}
		p.put(inst)
	}()

	if inst.spec.QEMU == nil || inst.spec.QEMU.MachineType == "" || inst.spec.QEMU.Version.IsZero() {
		return fmt.Errorf("%w: the QEMU machine type of the VM is unknown", vm.ErrSnapshotUnsupported)
	}
	if err := prepareSnapshotDir(dir); err != nil {
		return err
	}
	if err := writeSnapshotCA(dir, inst.ca); err != nil {
		_ = removeSnapshot(dir)
		return err
	}

	statePath := filepath.Join(dir, snapshotQEMUStateFile)
	out, _ := migrationURIs(inst.spec.QEMU.Version, statePath)
	err = inst.qmp(ctx, func(c *qmpClient) error {
		st, err := c.status(ctx)
		if err != nil {
			return err
		}
		wasRunning = st == "running"
		if err := c.pause(ctx); err != nil {
			return err
		}
		if err := c.saveState(ctx, out); err != nil {
			return fmt.Errorf("save VM state: %w", err)
		}
		return nil
	})
	if err == nil {
		// QEMU does not flush the stream it wrote.
		err = syncFile(statePath)
	}
	if err != nil {
		_ = removeSnapshot(dir)
		return err
	}
	saved := time.Now()

	// From here the VM is gone whatever happens next.
	stopped = true
	if inst.lifetimeTimer != nil {
		inst.lifetimeTimer.Stop()
	}
	qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	if qerr := inst.qmp(qctx, func(c *qmpClient) error { return c.quit(qctx) }); qerr != nil {
		log.Warn("QMP quit failed, will force kill", "error", qerr)
	}
	cancel()
	inst.waitExit(10 * time.Second)
	inst.releaseHost()
	p.forget(id)
	defer func() {
		if err != nil {
			inst.removeFiles()
			_ = removeSnapshot(dir)
			err = fmt.Errorf("%w: %w", vm.ErrDestroyedDuringSuspend, err)
		}
	}()

	if err := syncFile(inst.tmpDisk); err != nil {
		return err
	}
	moves := []struct{ from, to string }{
		{inst.tmpDisk, filepath.Join(dir, snapshotQEMUDiskFile)},
		{inst.tmpSeed, filepath.Join(dir, snapshotSeedFile)},
		{inst.tmpVars, filepath.Join(dir, snapshotNVRAMFile)},
	}
	for _, m := range moves {
		if err := disk.MoveFile(m.from, m.to); err != nil {
			return err
		}
	}

	if err := writeSnapshotManifest(dir, snapshotManifest{
		Format:      snapshotFormat,
		Arch:        runtime.GOARCH,
		OS:          runtime.GOOS,
		ID:          inst.id,
		Token:       inst.token,
		SuspendedAt: time.Now().UTC(),
		Spec:        inst.spec,
	}); err != nil {
		return err
	}

	log.Info("local VM suspended", "save", saved.Sub(start), "total", time.Since(start))
	return nil
}

// Resume starts the VM saved in dir. See vm.Suspender.
//
// QEMU starts with the saved command line plus "-incoming defer", loads the
// migration stream, and continues only after the host listens on the vsock
// port again.
func (p *Provider) Resume(ctx context.Context, dir string, opts vm.ResumeOpts) (_ *vm.VM, _ *vm.RunnerConn, err error) {
	start := time.Now()
	m, err := readSnapshotManifest(dir)
	if err != nil {
		return nil, nil, err
	}
	if _, err := p.lookup(m.ID); err == nil {
		return nil, nil, fmt.Errorf("VM %s is already running", m.ID)
	}
	qemuBin, err := findQEMU()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", vm.ErrSnapshotUnsupported, err)
	}
	current, err := qemuBinaryVersion(qemuBin)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", vm.ErrSnapshotUnsupported, err)
	}
	if err := checkQEMUSnapshot(m.Spec, current, os.Stat); err != nil {
		return nil, nil, err
	}
	q := m.Spec.QEMU
	log := slog.With("vm", m.ID, "dir", dir)

	// The guest kernel keeps its CID, and the guest runner dials the port it
	// read at boot. Another VM that holds either now leaves only a cold
	// start.
	if p.inUse(func(inst *vmInstance) bool { return inst.cid == q.GuestCID }) {
		return nil, nil, fmt.Errorf("%w: vsock CID %d is in use by another VM", vm.ErrSnapshotUnsupported, q.GuestCID)
	}
	if free, err := guestCIDFree(q.GuestCID); err != nil {
		log.Warn("could not check the vsock CID; QEMU checks it at start", "cid", q.GuestCID, "error", err)
	} else if !free {
		return nil, nil, fmt.Errorf("%w: vsock CID %d is in use on this host", vm.ErrSnapshotUnsupported, q.GuestCID)
	}

	var (
		inst    = &vmInstance{id: m.ID, token: m.Token, spec: m.Spec, cid: q.GuestCID, waitDone: make(chan struct{})}
		cmd     *exec.Cmd
		success bool
	)
	defer func() {
		if success {
			return
		}
		if cmd != nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
		inst.cleanup()
	}()

	// Listen first: this also tells whether the port is free.
	listener, err := vsock.Listen(m.Spec.VsockPort, nil)
	if errors.Is(err, unix.EADDRINUSE) {
		return nil, nil, fmt.Errorf("%w: vsock port %d is in use", vm.ErrSnapshotUnsupported, m.Spec.VsockPort)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("vsock listen: %w", err)
	}
	inst.listener = listener

	if inst.ca, err = resumeCA(dir, log); err != nil {
		return nil, nil, err
	}

	// The snapshot stays intact until the VM runs, so a failed resume can be
	// tried again. QEMU writes to the disk and the OVMF variables, so those
	// are copies; it only reads the state file, which it reads in place.
	if err := inst.newResumeFiles(); err != nil {
		return nil, nil, err
	}
	copies := []struct{ from, to string }{
		{filepath.Join(dir, snapshotQEMUDiskFile), inst.tmpDisk},
		{filepath.Join(dir, snapshotSeedFile), inst.tmpSeed},
		{filepath.Join(dir, snapshotNVRAMFile), inst.tmpVars},
	}
	for _, c := range copies {
		if err := disk.CloneOrCopy(c.from, c.to); err != nil {
			return nil, nil, err
		}
	}

	// The guest was told the cache ports at boot, so they come from the
	// snapshot. A handler that is not passed again stays unbound.
	netCfg := opts.Network
	netCfg.ImageCachePort = m.Spec.ImageCachePort
	netCfg.NixCachePort = m.Spec.NixCachePort
	if inst.net, err = startQEMUNetwork(inst.ca, netCfg); err != nil {
		return nil, nil, err
	}

	args := qemuArgs(qemuLaunch{
		Spec:        m.Spec,
		MachineType: q.MachineType,
		Disk:        inst.tmpDisk,
		Seed:        inst.tmpSeed,
		Vars:        inst.tmpVars,
		QMPSock:     inst.qmpSock,
		Incoming:    true,
	})
	log.Info("starting QEMU from a snapshot", "cid", q.GuestCID, "vsockPort", m.Spec.VsockPort, "machine", q.MachineType)
	// The VM outlives this call, so QEMU is not bound to ctx. Destroy ends it.
	if cmd, err = startQEMU(context.Background(), qemuBin, args, inst.net, opts.OnConsoleOutput); err != nil {
		cmd = nil
		return nil, nil, err
	}
	inst.cmd = cmd

	_, in := migrationURIs(current, filepath.Join(dir, snapshotQEMUStateFile))
	err = func() error {
		dctx, cancel := context.WithTimeout(ctx, qemuStartTimeout)
		defer cancel()
		c, err := dialQMP(dctx, inst.qmpSock)
		if err != nil {
			return err
		}
		defer c.Close()
		if err := c.loadState(ctx, in); err != nil {
			return fmt.Errorf("restore VM state: %w", err)
		}
		return c.execute(ctx, "cont", nil, nil)
	}()
	if err != nil {
		return nil, nil, err
	}
	restored := time.Now()

	p.register(inst, 0)
	success = true

	if err := removeSnapshot(dir); err != nil {
		log.Warn("could not remove the snapshot after resume", "error", err)
	}
	log.Info("local VM resumed", "restore", restored.Sub(start), "total", time.Since(start))
	return inst.vm(), &vm.RunnerConn{
		Listener:        inst.listener,
		ExpectedPeerCID: q.GuestCID,
	}, nil
}

// newResumeFiles names the temp files a resumed VM runs from. They use the
// same prefixes as at create, so the startup sweep removes what a crash
// leaves behind.
func (inst *vmInstance) newResumeFiles() error {
	f, err := os.CreateTemp("", "kvarn-disk-*.qcow2")
	if err != nil {
		return fmt.Errorf("create temp disk file: %w", err)
	}
	name := f.Name()
	f.Close()
	// The copy creates the file, and refuses one that exists.
	if err := os.Remove(name); err != nil {
		return fmt.Errorf("clear temp disk file: %w", err)
	}
	inst.tmpDisk = name
	inst.tmpSeed = name + ".cidata.iso"
	inst.qmpSock = name + ".qmp"

	v, err := os.CreateTemp("", "kvarn-ovmf-vars-*.fd")
	if err != nil {
		return fmt.Errorf("create temp OVMF vars file: %w", err)
	}
	inst.tmpVars = v.Name()
	v.Close()
	if err := os.Remove(inst.tmpVars); err != nil {
		return fmt.Errorf("clear temp OVMF vars file: %w", err)
	}
	return nil
}

// qemuBinaryVersion runs "qemu --version". Resume needs the version before
// QEMU starts, to know whether this QEMU can load the snapshot at all.
func qemuBinaryVersion(bin string) (qemuVersion, error) {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return qemuVersion{}, fmt.Errorf("read QEMU version: %w", err)
	}
	return parseQEMUVersion(string(out))
}

// vhostVsockSetGuestCID is VHOST_VSOCK_SET_GUEST_CID from
// <linux/vhost.h>: _IOW(VHOST_VIRTIO, 0x60, __u64).
const vhostVsockSetGuestCID = 0x4008af60

// guestCIDFree reports whether no VM on this host holds the vsock CID. It
// asks the kernel directly: it claims the CID on a new vhost-vsock handle,
// which fails with EADDRINUSE when the CID is taken, and closing the handle
// gives the CID back at once. This also sees VMs that other tools started.
func guestCIDFree(cid uint32) (bool, error) {
	f, err := os.OpenFile("/dev/vhost-vsock", os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	v := uint64(cid)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), vhostVsockSetGuestCID, uintptr(unsafe.Pointer(&v)))
	switch errno {
	case 0:
		return true, nil
	case unix.EADDRINUSE:
		return false, nil
	default:
		return false, fmt.Errorf("set guest CID: %w", errno)
	}
}
