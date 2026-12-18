//go:build darwin

package local

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Code-Hex/vz/v3"
	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/disk"
)

// Pause stops the vCPUs of the VM.
func (p *Provider) Pause(_ context.Context, id string) error {
	inst, err := p.lookup(id)
	if err != nil {
		return err
	}
	return inst.pause()
}

// Unpause starts the vCPUs of a paused VM again.
func (p *Provider) Unpause(_ context.Context, id string) error {
	inst, err := p.lookup(id)
	if err != nil {
		return err
	}
	return inst.unpause()
}

func (inst *vmInstance) pause() error {
	switch inst.machine.State() {
	case vz.VirtualMachineStatePaused:
		return nil
	case vz.VirtualMachineStateRunning:
	default:
		return fmt.Errorf("VM %s cannot be paused in state %s", inst.id, inst.machine.State())
	}
	if err := inst.machine.Pause(); err != nil {
		return fmt.Errorf("pause VM %s: %w", inst.id, err)
	}
	return nil
}

func (inst *vmInstance) unpause() error {
	switch inst.machine.State() {
	case vz.VirtualMachineStateRunning:
		return nil
	case vz.VirtualMachineStatePaused:
	default:
		return fmt.Errorf("VM %s cannot be unpaused in state %s", inst.id, inst.machine.State())
	}
	if err := inst.machine.Resume(); err != nil {
		return fmt.Errorf("unpause VM %s: %w", inst.id, err)
	}
	return nil
}

// Suspend saves the VM into dir and destroys it. See vm.Suspender.
//
// The order is what makes a failure safe. Everything up to and including the
// state save leaves the VM able to continue, so a failure there unpauses it
// and returns it to the table. The VM is stopped only after the save, and the
// disk moves only after the stop, when nothing writes to it anymore. The
// manifest is written last, so a snapshot without one is never resumed.
func (p *Provider) Suspend(_ context.Context, id string, dir string) (err error) {
	start := time.Now()
	inst, err := p.take(id)
	if err != nil {
		return err
	}
	log := slog.With("vm", id, "dir", dir)

	// Until the VM is stopped, any failure gives the VM back unchanged.
	stopped := false
	wasRunning := inst.machine.State() == vz.VirtualMachineStateRunning
	defer func() {
		if err == nil || stopped {
			return
		}
		if wasRunning {
			if uerr := inst.unpause(); uerr != nil {
				log.Error("could not unpause VM after a failed suspend", "error", uerr)
			}
		}
		p.put(inst)
	}()

	if len(inst.spec.MachineID) == 0 {
		return fmt.Errorf("%w: the VM has no machine identifier", vm.ErrSnapshotUnsupported)
	}
	if err := snapshotSupport(inst.config); err != nil {
		return err
	}
	if err := prepareSnapshotDir(dir); err != nil {
		return err
	}
	if err := writeSnapshotCA(dir, inst.ca); err != nil {
		_ = removeSnapshot(dir)
		return err
	}

	if err := inst.pause(); err != nil {
		_ = removeSnapshot(dir)
		return err
	}
	statePath := filepath.Join(dir, snapshotStateFile)
	if err := saveMachineState(inst.machine, statePath); err != nil {
		_ = removeSnapshot(dir)
		return fmt.Errorf("save VM state: %w", err)
	}
	saved := time.Now()

	// From here the VM is gone whatever happens next.
	stopped = true
	inst.stop()
	inst.release()
	defer func() {
		if err != nil {
			inst.files.remove()
			_ = removeSnapshot(dir)
			err = fmt.Errorf("%w: %w", vm.ErrDestroyedDuringSuspend, err)
		}
	}()

	if err := syncFile(inst.files.disk); err != nil {
		return err
	}
	moves := []struct{ from, to string }{
		{inst.files.disk, filepath.Join(dir, snapshotDiskFile)},
		{inst.files.seed, filepath.Join(dir, snapshotSeedFile)},
		{inst.files.nvram, filepath.Join(dir, snapshotNVRAMFile)},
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
func (p *Provider) Resume(_ context.Context, dir string, opts vm.ResumeOpts) (_ *vm.VM, _ *vm.RunnerConn, err error) {
	start := time.Now()
	m, err := readSnapshotManifest(dir)
	if err != nil {
		return nil, nil, err
	}
	if err := snapshotSupport(nil); err != nil {
		return nil, nil, err
	}
	if len(m.Spec.MachineID) == 0 {
		return nil, nil, fmt.Errorf("%w: the snapshot has no machine identifier", vm.ErrSnapshotUnsupported)
	}
	if _, err := p.lookup(m.ID); err == nil {
		return nil, nil, fmt.Errorf("VM %s is already running", m.ID)
	}
	log := slog.With("vm", m.ID, "dir", dir)

	ca, err := resumeCA(dir, log)
	if err != nil {
		return nil, nil, err
	}

	var (
		files   vmFiles
		hostNet *hostNetwork
		console *consoleLink
		machine *vz.VirtualMachine
	)
	defer func() {
		if err == nil {
			return
		}
		if machine != nil && machine.CanStop() {
			_ = machine.Stop()
		}
		if console != nil {
			console.Close()
		}
		if hostNet != nil {
			hostNet.Close()
		}
		files.remove()
	}()

	// The snapshot stays intact until the VM runs, so a failed resume can be
	// tried again. On APFS the clones cost nothing.
	files, err = p.newVMFiles()
	if err != nil {
		return nil, nil, err
	}
	copies := []struct{ from, to string }{
		{filepath.Join(dir, snapshotDiskFile), files.disk},
		{filepath.Join(dir, snapshotSeedFile), files.seed},
		{filepath.Join(dir, snapshotNVRAMFile), files.nvram},
	}
	for _, c := range copies {
		if err := disk.CloneOrCopy(c.from, c.to); err != nil {
			return nil, nil, err
		}
	}

	// The guest was told the cache and git ports at boot, so they come from
	// the snapshot. A handler that is not passed again stays unbound.
	netCfg := opts.Network
	netCfg.ImageCachePort = m.Spec.ImageCachePort
	netCfg.NixCachePort = m.Spec.NixCachePort
	netCfg.GitPort = m.Spec.GitPort
	hostNet, err = startHostNetwork(ca, netCfg)
	if err != nil {
		return nil, nil, err
	}
	console, err = startConsole(opts.OnConsoleOutput)
	if err != nil {
		return nil, nil, err
	}

	config, err := buildConfig(m.Spec, files, false, hostNet.vmFile, console.vmFile)
	if err != nil {
		return nil, nil, err
	}
	if err := snapshotSupport(config); err != nil {
		return nil, nil, err
	}
	machine, err = vz.NewVirtualMachine(config)
	if err != nil {
		return nil, nil, fmt.Errorf("create VM: %w", err)
	}
	watchState(log, machine)

	if err := restoreMachineState(machine, filepath.Join(dir, snapshotStateFile)); err != nil {
		return nil, nil, fmt.Errorf("restore VM state: %w", err)
	}
	restored := time.Now()

	// Listen before the guest runs, so the runner's first dial after the
	// vsock reset finds the listener.
	listener, err := listenRunner(machine, m.Spec.VsockPort)
	if err != nil {
		return nil, nil, err
	}
	if err := machine.Resume(); err != nil {
		listener.Close()
		return nil, nil, fmt.Errorf("resume VM: %w", err)
	}

	inst := &vmInstance{
		id:      m.ID,
		token:   m.Token,
		machine: machine,
		config:  config,
		spec:    m.Spec,
		files:   files,
		ca:      ca,
		console: console,
		net:     hostNet,
	}
	p.put(inst)

	if err := removeSnapshot(dir); err != nil {
		log.Warn("could not remove the snapshot after resume", "error", err)
	}
	log.Info("local VM resumed", "restore", restored.Sub(start), "total", time.Since(start))
	return inst.vm(), runnerConn(listener), nil
}
