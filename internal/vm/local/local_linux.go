//go:build linux

package local

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aholstenson/kvarn/internal/egress/link"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/runnerbin"
	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/disk"
	"github.com/aholstenson/kvarn/internal/vm/local/vmtable"
	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip"
)

// ovmfSearchDirs lists directories where OVMF firmware may be installed
// across common Linux distributions.
var ovmfSearchDirs = []string{
	"/usr/share/OVMF",          // Debian/Ubuntu
	"/usr/share/edk2/ovmf",     // Fedora
	"/usr/share/edk2-ovmf/x64", // Arch (edk2-ovmf)
	"/usr/share/edk2-ovmf",     // Arch (older)
	"/usr/share/qemu",          // openSUSE
}

// ovmfFirmware holds a matched pair of OVMF CODE and VARS files.
type ovmfFirmware struct {
	codePath string
	varsPath string
}

type Provider struct {
	mu       sync.Mutex
	vms      map[string]*vmInstance
	nextCID  atomic.Uint32
	nextPort atomic.Uint32
	table    *vmtable.Store
}

var (
	_ vm.Provider  = (*Provider)(nil)
	_ vm.Pauser    = (*Provider)(nil)
	_ vm.Suspender = (*Provider)(nil)
)

// gatewayMAC is the address of the host side of every VM's link. It is fixed
// so that a restored guest, which remembers it in its neighbour cache, still
// reaches a rebuilt gateway.
const gatewayMAC = tcpip.LinkAddress("\x02\x00\x00\x00\x00\x01")

// NewProvider creates a Provider, reaps any orphaned QEMU children left behind
// by an earlier crash, and seeds the vsock CID counter above any CIDs still in
// use so a fresh start can't collide with surviving guests.
func NewProvider() *Provider {
	p := &Provider{}

	table, err := vmtable.Open(vmtable.DefaultPath())
	if err != nil {
		slog.Warn("vm table open failed; continuing without orphan reaping", "error", err)
	} else {
		p.table = table
		reapOrphans(table, walkQEMUProcs("/proc"))
	}

	// Reaping frees what the table knew about; this catches the rest — files
	// from a VM whose table entry was never written, and files whose owning
	// process died without cleaning up after itself.
	sweepStaleVMFiles(os.TempDir())

	if highest := highestCID(walkQEMUProcs("/proc")); highest > 0 {
		// allocateCID does nextCID.Add(1)+2, so storing (highest-2) makes the
		// next call yield (highest+1), safely above all running guests.
		p.nextCID.Store(highest - 2)
	}
	return p
}

type vmInstance struct {
	id      string
	token   string
	spec    machineSpec
	ca      *egressproxy.CA
	cmd     *exec.Cmd
	cid     uint32
	qmpSock string
	tmpDisk string
	tmpSeed string
	tmpVars string
	net     *qemuNetwork
	// listener is the host vsock listener the runner dials. A host vsock
	// port stays bound until it is closed, so Suspend closes it: Resume
	// listens on the same port again, because the guest dials that port.
	listener      net.Listener
	lifetimeTimer *time.Timer
	// qmpMu serializes QMP sessions: QEMU serves one client at a time, and a
	// second session would wait for the greeting until the first ends.
	qmpMu sync.Mutex
	// waitDone is closed by the watcher goroutine after cmd.Wait() returns,
	// ensuring QEMU is always reaped exactly once.
	waitDone chan struct{}
	waitErr  error
	// reaped is set by the watcher, under Provider.mu, once it has decided
	// who cleans up. An instance that comes back to the map after that must
	// be cleaned up by whoever puts it back.
	reaped bool
}

// cleanup releases per-VM resources. Safe to call from either Destroy or
// the watcher goroutine after an unexpected QEMU exit, but only one of
// them should call it for a given instance.
func (inst *vmInstance) cleanup() {
	inst.releaseHost()
	inst.removeFiles()
}

// releaseHost closes the host side of the VM: its network, its runner
// listener and its QMP socket. The disk files stay.
func (inst *vmInstance) releaseHost() {
	if inst.net != nil {
		inst.net.Close()
	}
	if inst.listener != nil {
		_ = inst.listener.Close()
	}
	os.Remove(inst.qmpSock)
}

// removeFiles deletes the files the VM runs from.
func (inst *vmInstance) removeFiles() {
	for _, p := range []string{inst.tmpDisk, inst.tmpSeed, inst.tmpVars} {
		if p != "" {
			os.Remove(p)
		}
	}
}

// qmp runs fn in a new QMP session with the VM.
func (inst *vmInstance) qmp(ctx context.Context, fn func(*qmpClient) error) error {
	inst.qmpMu.Lock()
	defer inst.qmpMu.Unlock()
	c, err := dialQMP(ctx, inst.qmpSock)
	if err != nil {
		return err
	}
	defer c.Close()
	return fn(c)
}

func (inst *vmInstance) vm() *vm.VM {
	return &vm.VM{
		ID:         inst.id,
		Token:      inst.token,
		ProxyCAPEM: inst.ca.CertPEM(),
		DialGuest:  inst.net.network.DialGuest,
	}
}

func (p *Provider) Name() string { return "local" }

func (p *Provider) PrepareImage(_ context.Context, base vm.BaseImage) (*vm.ProviderImage, error) {
	return &vm.ProviderImage{Base: &base}, nil
}

func (p *Provider) Create(ctx context.Context, opts vm.CreateOpts) (*vm.VM, *vm.RunnerConn, error) {
	if opts.Image == nil || opts.Image.Base == nil {
		return nil, nil, errors.New("prepared image with base paths is required")
	}

	base := opts.Image.Base
	if base.DiskImagePath == "" {
		return nil, nil, errors.New("disk image path is required")
	}

	qemuBin, err := findQEMU()
	if err != nil {
		return nil, nil, err
	}

	ovmf, err := findOVMF()
	if err != nil {
		return nil, nil, err
	}

	log := slog.With("disk", base.DiskImagePath)

	// Track temp files for cleanup on failure.
	var tmpDisk, tmpSeed, tmpVars, qmpSock string
	var hostNet *qemuNetwork
	var cmd *exec.Cmd
	success := false
	defer func() {
		if success {
			return
		}
		if cmd != nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
		if hostNet != nil {
			hostNet.Close()
		}
		for _, p := range []string{tmpDisk, tmpSeed, tmpVars, qmpSock} {
			if p != "" {
				os.Remove(p)
			}
		}
	}()

	// Give this VM a qcow2 overlay over the shared base image rather than its
	// own copy: the base image is read-only for the VM's whole life, and the
	// disk is discarded on teardown, so there is nothing to gain from
	// duplicating it. Boot no longer waits on a full-image copy.
	tmpDiskFile, err := os.CreateTemp("", "kvarn-disk-*.qcow2")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp disk file: %w", err)
	}
	tmpDisk = tmpDiskFile.Name()
	tmpDiskFile.Close()

	diskSize := opts.DiskSizeBytes
	if diskSize == 0 {
		diskSize = project.DefaultDiskSize
	}
	if err := disk.CreateOverlayQcow2(tmpDisk, base.DiskImagePath, diskSize); err != nil {
		return nil, nil, fmt.Errorf("create disk overlay: %w", err)
	}

	// Allocate unique CID and vsock port for this VM.
	cid := p.allocateCID()
	vsockPort := p.allocatePort()

	spec := machineSpec{
		CPUs:          opts.CPUs,
		MemoryBytes:   opts.MemoryBytes,
		DiskSizeBytes: diskSize,
		VsockPort:     vsockPort,
		QEMU: &qemuSpec{
			GuestCID:     cid,
			FirmwareCode: ovmf.codePath,
		},
	}
	if spec.CPUs == 0 {
		spec.CPUs = project.DefaultCPUs
	}
	if spec.MemoryBytes == 0 {
		spec.MemoryBytes = project.DefaultMemory
	}
	if opts.Network.ImageCacheHandler != nil && opts.Network.ImageCachePort != 0 {
		spec.ImageCachePort = opts.Network.ImageCachePort
	}
	if opts.Network.NixCacheHandler != nil && opts.Network.NixCachePort != 0 {
		spec.NixCachePort = opts.Network.NixCachePort
	}
	// An explicit MAC keeps the guest NIC address out of QEMU's defaults,
	// which a restore must match.
	if spec.MAC, err = randomMAC(); err != nil {
		return nil, nil, err
	}
	if info, err := os.Stat(ovmf.codePath); err == nil {
		spec.QEMU.FirmwareCodeSize = info.Size()
	}
	// The overlay records the absolute path of its base, so that is the
	// file a restore reads through to.
	if abs, err := filepath.Abs(base.DiskImagePath); err == nil {
		spec.QEMU.BackingImage = abs
		spec.QEMU.BackingSize, spec.QEMU.BackingModTime, _ = backingInfo(abs)
	}

	// Generate per-VM CA so the proxy can MITM TLS. The public certificate
	// is returned on the VM for the caller to install into the guest trust
	// store over the runner connection.
	ca, err := egressproxy.GenerateCA()
	if err != nil {
		return nil, nil, fmt.Errorf("generate proxy CA: %w", err)
	}

	// Local providers always boot host-arch VMs, so the embedded runner for
	// runtime.GOARCH is exactly what the guest needs.
	runnerBin, err := runnerbin.Bytes(runtime.GOARCH)
	if err != nil {
		return nil, nil, fmt.Errorf("load embedded runner: %w", err)
	}

	// Create cloud-init seed disk.
	tmpSeed = tmpDisk + ".cidata.iso"
	cloudInit := disk.CloudInitOpts{
		Token:                     opts.Token,
		VsockPort:                 vsockPort,
		Runner:                    runnerBin,
		ImageCacheUpstreams:       opts.Network.ImageCacheUpstreams,
		NixCacheUpstreams:         opts.Network.NixCacheUpstreams,
		NixCacheTrustedPublicKeys: opts.Network.NixCacheTrustedPublicKeys,
	}
	if spec.ImageCachePort != 0 {
		cloudInit.ImageCacheAddr = fmt.Sprintf("%s:%d", link.GatewayIP, spec.ImageCachePort)
	}
	if spec.NixCachePort != 0 {
		cloudInit.NixCacheAddr = fmt.Sprintf("%s:%d", link.GatewayIP, spec.NixCachePort)
	}
	if err := disk.CreateCloudInitDisk(tmpSeed, cloudInit); err != nil {
		return nil, nil, fmt.Errorf("create cloud-init seed disk: %w", err)
	}

	// Copy OVMF_VARS to a writable per-VM temp file.
	tmpVarsFile, err := os.CreateTemp("", "kvarn-ovmf-vars-*.fd")
	if err != nil {
		return nil, nil, fmt.Errorf("create temp OVMF vars file: %w", err)
	}
	tmpVars = tmpVarsFile.Name()
	tmpVarsFile.Close()

	if err := copyFile(ovmf.varsPath, tmpVars); err != nil {
		return nil, nil, fmt.Errorf("copy OVMF vars: %w", err)
	}

	// Create QMP socket path.
	qmpSock = tmpDisk + ".qmp"

	// Bring up the netstack and proxy so they are ready before the VM
	// starts emitting frames.
	hostNet, err = startQEMUNetwork(ca, opts.Network)
	if err != nil {
		return nil, nil, err
	}

	args := qemuArgs(qemuLaunch{
		Spec:        spec,
		MachineType: qemuMachineAlias,
		Disk:        tmpDisk,
		Seed:        tmpSeed,
		Vars:        tmpVars,
		QMPSock:     qmpSock,
	})

	log.Info("starting QEMU", "cid", cid, "vsockPort", vsockPort, "cpus", spec.CPUs, "memoryMB", spec.MemoryBytes/(1024*1024))

	cmd, err = startQEMU(ctx, qemuBin, args, hostNet, opts.OnConsoleOutput)
	if err != nil {
		cmd = nil
		return nil, nil, err
	}

	// Connect to QMP and record what a later restore must match. A VM whose
	// machine type is unknown still runs, but cannot be suspended.
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	c, err := dialQMP(qctx, qmpSock)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("QMP handshake: %w", err)
	}
	if v, err := c.version(qctx); err == nil {
		spec.QEMU.Version = v
		if mt, err := c.machineType(qctx, qemuMachineAlias); err == nil {
			spec.QEMU.MachineType = mt
		} else {
			log.Warn("could not resolve the QEMU machine type; this VM cannot be suspended", "error", err)
		}
	} else {
		log.Warn("could not read the QEMU version; this VM cannot be suspended", "error", err)
	}
	c.Close()
	cancel()

	// Listen on vsock for the runner to connect.
	listener, err := vsock.Listen(vsockPort, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("vsock listen: %w", err)
	}

	id := fmt.Sprintf("local-%d", time.Now().UnixNano())

	inst := &vmInstance{
		id:       id,
		token:    opts.Token,
		spec:     spec,
		ca:       ca,
		cmd:      cmd,
		cid:      cid,
		qmpSock:  qmpSock,
		tmpDisk:  tmpDisk,
		tmpSeed:  tmpSeed,
		tmpVars:  tmpVars,
		net:      hostNet,
		listener: listener,
		waitDone: make(chan struct{}),
	}
	p.register(inst, opts.MaxLifetime)

	slog.Info("local VM started", "vm", id, "cid", cid, "vsockPort", vsockPort)

	success = true
	return inst.vm(), &vm.RunnerConn{
		Listener:        listener,
		ExpectedPeerCID: cid,
	}, nil
}

// register records a started VM in the VM table and the provider map, and
// starts the watcher that reaps its QEMU.
func (p *Provider) register(inst *vmInstance, maxLifetime time.Duration) {
	now := time.Now()
	var deadline time.Time
	if maxLifetime > 0 {
		deadline = now.Add(maxLifetime)
	}

	// Persist before publishing so a crash between cmd.Start() and the table
	// flush still leaves enough on disk for the next NewProvider to reap us.
	if p.table != nil {
		// /proc/<pid>/comm is truncated to 15 bytes; record exactly what /proc
		// will report so the reaper's pid-recycle check is exact.
		comm, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", inst.cmd.Process.Pid))
		entry := vmtable.Entry{
			ID:        inst.id,
			PID:       inst.cmd.Process.Pid,
			CID:       inst.cid,
			VsockPort: inst.spec.VsockPort,
			QMPSock:   inst.qmpSock,
			TmpDisk:   inst.tmpDisk,
			TmpSeed:   inst.tmpSeed,
			TmpVars:   inst.tmpVars,
			CreatedAt: now.UTC().Format(time.RFC3339Nano),
			Comm:      strings.TrimRight(string(comm), "\n"),
		}
		if !deadline.IsZero() {
			entry.Deadline = deadline.UTC().Format(time.RFC3339Nano)
		}
		if err := p.table.Add(entry); err != nil {
			slog.Warn("failed to persist VM table entry; orphan reaping may miss this VM on crash", "vm", inst.id, "error", err)
		}
	}

	p.mu.Lock()
	if p.vms == nil {
		p.vms = make(map[string]*vmInstance)
	}
	p.vms[inst.id] = inst
	if maxLifetime > 0 {
		id := inst.id
		inst.lifetimeTimer = time.AfterFunc(maxLifetime, func() { p.expireDeadline(id) })
	}
	p.mu.Unlock()

	// Reap QEMU exactly once. If it exits before Destroy is called we
	// claim the instance from the map and run cleanup ourselves so we
	// don't leak a zombie or its temp files.
	go p.watchQEMU(inst.id, inst)
}

// startQEMU starts QEMU with args and forwards its serial console. The
// network device gets the VM end of hostNet as file descriptor 3. QEMU is
// bound to ctx the way exec.CommandContext binds a process.
func startQEMU(ctx context.Context, bin string, args []string, hostNet *qemuNetwork, onOutput func(string)) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.ExtraFiles = []*os.File{hostNet.vmFile}

	// Capture serial output from stdout.
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	cmd.Stderr = cmd.Stdout // merge stderr into stdout

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start QEMU: %w", err)
	}
	// QEMU owns the VM end now; close our reference so the kernel can
	// reclaim the socket cleanly when QEMU exits.
	hostNet.vmFile.Close()

	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
		for scanner.Scan() {
			if onOutput != nil {
				onOutput(scanner.Text() + "\n")
			}
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, os.ErrClosed) {
			slog.Debug("serial console reader stopped", "error", err)
		}
	}()
	return cmd, nil
}

// qemuNetwork is the host side of one VM's network: the netstack the guest
// NIC is wired to, and the egress proxy and caches bound on the gateway.
type qemuNetwork struct {
	network  *link.Network
	cancel   context.CancelFunc
	hostFile *os.File
	// vmFile is the socket pair end QEMU reads frames from. It is closed in
	// this process once QEMU holds it.
	vmFile *os.File
}

// startQEMUNetwork brings up the host side of a VM's network. A SOCK_STREAM
// socket pair carries length-prefixed ethernet frames between QEMU and the
// userspace netstack. The orchestrator owns the entire L3 fabric the VM
// sees; the egress proxy is the only reachable network endpoint.
//
// Every value the guest can see — the gateway address and MAC, the DNS
// forwarder, the proxy CA — is fixed or comes from the arguments, so a call
// with the same CA gives a restored guest the same network it was saved with.
func startQEMUNetwork(ca *egressproxy.CA, cfg vm.NetworkConfig) (_ *qemuNetwork, err error) {
	// Close-on-exec keeps the sockets of one VM out of the QEMU of every
	// other VM. ExtraFiles hands the VM end to its own QEMU regardless.
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("create network socket pair: %w", err)
	}
	h := &qemuNetwork{
		hostFile: os.NewFile(uintptr(fds[0]), "kvarn-vm-net-host"),
		vmFile:   os.NewFile(uintptr(fds[1]), "kvarn-vm-net-vm"),
	}
	defer func() {
		if err != nil {
			h.Close()
		}
	}()

	rw := link.NewStreamFrameRW(h.hostFile)
	ethEndpoint := link.NewEthernetEndpoint(rw, gatewayMAC, "", link.DefaultMTU)

	h.network, err = link.New(link.Config{Endpoint: ethEndpoint, HostAliases: cfg.HostAliases})
	if err != nil {
		return nil, fmt.Errorf("create userspace network: %w", err)
	}

	netCtx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go ethEndpoint.Run(netCtx)
	go func() { _ = h.network.Run(netCtx) }()

	if err := startProxy(netCtx, h.network, ca, cfg); err != nil {
		return nil, fmt.Errorf("start egress proxy: %w", err)
	}
	return h, nil
}

// Close stops the netstack and the proxy and closes both socket ends.
func (h *qemuNetwork) Close() {
	if h.cancel != nil {
		h.cancel()
	}
	if h.network != nil {
		h.network.Close()
	}
	h.hostFile.Close()
	h.vmFile.Close()
}

// randomMAC returns a random unicast, locally administered MAC address.
func randomMAC() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("create MAC address: %w", err)
	}
	b[0] = (b[0] | 0x02) &^ 0x01
	return net.HardwareAddr(b).String(), nil
}

// lookup returns the running instance with id.
func (p *Provider) lookup(id string) (*vmInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.vms[id]
	if !ok {
		return nil, fmt.Errorf("VM %s not found", id)
	}
	return inst, nil
}

// take removes the instance with id from the map and returns it, so that no
// other call, and not the watcher, acts on the VM while the caller does.
func (p *Provider) take(id string) (*vmInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst, ok := p.vms[id]
	if !ok {
		return nil, fmt.Errorf("VM %s not found", id)
	}
	delete(p.vms, id)
	return inst, nil
}

// put returns an instance to the map after an operation on it failed without
// harm. If QEMU exited in the meantime, the watcher left the cleanup to the
// owner, which is now this call.
func (p *Provider) put(inst *vmInstance) {
	p.mu.Lock()
	if !inst.reaped {
		if p.vms == nil {
			p.vms = make(map[string]*vmInstance)
		}
		p.vms[inst.id] = inst
		p.mu.Unlock()
		return
	}
	if inst.lifetimeTimer != nil {
		inst.lifetimeTimer.Stop()
	}
	p.mu.Unlock()
	slog.Warn("QEMU exited during a failed suspend", "vm", inst.id, "error", inst.waitErr)
	inst.cleanup()
	p.forget(inst.id)
}

// forget removes the VM table entry of id.
func (p *Provider) forget(id string) {
	if p.table == nil {
		return
	}
	if err := p.table.Remove(id); err != nil {
		slog.Warn("failed to remove VM table entry", "vm", id, "error", err)
	}
}

func (p *Provider) Destroy(ctx context.Context, id string) error {
	inst, err := p.take(id)
	if err != nil {
		return err
	}
	if inst.lifetimeTimer != nil {
		inst.lifetimeTimer.Stop()
	}

	// Attempt graceful shutdown via QMP.
	qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	err = inst.qmp(qctx, func(c *qmpClient) error {
		return c.execute(qctx, "system_powerdown", nil, nil)
	})
	cancel()
	if err != nil {
		slog.Warn("QMP shutdown failed, will force kill", "vm", id, "error", err)
	}

	// Wait up to 10s for graceful exit. The watcher goroutine owns
	// cmd.Wait(); we only observe completion via waitDone.
	inst.waitExit(10 * time.Second)

	inst.cleanup()
	p.forget(id)
	slog.Info("local VM destroyed", "vm", id)
	return nil
}

// waitExit waits up to timeout for QEMU to exit and kills it after that.
func (inst *vmInstance) waitExit(timeout time.Duration) {
	select {
	case <-inst.waitDone:
	case <-time.After(timeout):
		slog.Warn("QEMU did not exit gracefully, killing", "vm", inst.id)
		inst.cmd.Process.Kill()
		<-inst.waitDone
	}
}

// expireDeadline destroys a VM that has exceeded its configured max lifetime.
// Runs from time.AfterFunc, so it must not assume the VM still exists: the
// watcher may have already cleaned up after an unexpected QEMU exit.
func (p *Provider) expireDeadline(id string) {
	p.mu.Lock()
	_, ok := p.vms[id]
	p.mu.Unlock()
	if !ok {
		return
	}
	slog.Warn("VM exceeded max lifetime, destroying", "vm", id)
	if err := p.Destroy(context.Background(), id); err != nil {
		slog.Warn("max-lifetime destroy failed", "vm", id, "error", err)
	}
}

// watchQEMU reaps a running QEMU process and cleans up after an unexpected
// exit. It must be started exactly once per registered vmInstance, after
// the instance has been inserted into p.vms.
func (p *Provider) watchQEMU(id string, inst *vmInstance) {
	inst.waitErr = inst.cmd.Wait()
	close(inst.waitDone)

	// If the instance is still in the map, Destroy has not been called
	// and ownership of cleanup falls to us. An instance that a suspend took
	// out of the map is cleaned up by that suspend.
	p.mu.Lock()
	inst.reaped = true
	_, stillRegistered := p.vms[id]
	if stillRegistered {
		delete(p.vms, id)
		if inst.lifetimeTimer != nil {
			inst.lifetimeTimer.Stop()
		}
	}
	p.mu.Unlock()

	if stillRegistered {
		slog.Warn("QEMU exited unexpectedly", "vm", id, "error", inst.waitErr)
		inst.cleanup()
		p.forget(id)
	}
}

func (p *Provider) List(_ context.Context) ([]*vm.VM, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var vms []*vm.VM
	for id := range p.vms {
		vms = append(vms, &vm.VM{
			ID: id,
		})
	}
	return vms, nil
}

func (p *Provider) allocateCID() uint32 {
	// CIDs 0-2 are reserved (hypervisor, local, host). nextCID starts at 0
	// (yielding CID 3 on first call) or is pre-seeded by NewProvider() to
	// avoid collisions with already-running VMs after an orchestrator restart.
	// A resumed VM keeps the CID it was saved with, which the counter of
	// this process may not have passed yet, so a CID in use is skipped.
	for {
		cid := p.nextCID.Add(1) + 2
		if !p.inUse(func(inst *vmInstance) bool { return inst.cid == cid }) {
			return cid
		}
	}
}

func (p *Provider) allocatePort() uint32 {
	// Start vsock ports at 1024 to avoid privileged range. A resumed VM keeps
	// its port, so a port in use is skipped.
	for {
		port := p.nextPort.Add(1) + 1023
		if !p.inUse(func(inst *vmInstance) bool { return inst.spec.VsockPort == port }) {
			return port
		}
	}
}

// inUse reports whether a VM in the map matches.
func (p *Provider) inUse(match func(*vmInstance) bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, inst := range p.vms {
		if match(inst) {
			return true
		}
	}
	return false
}

// reapOrphans terminates QEMU children left behind by an earlier orchestrator
// run. It is called from NewProvider before any new VMs are admitted so the
// host is free of stale CIDs, temp files, and resource holders.
//
// The table is authoritative for what to clean up: every recorded entry whose
// PID is gone has its temp files removed; every entry whose PID is alive and
// whose /proc/<pid>/comm still matches is SIGTERMed (then SIGKILLed) and
// likewise cleaned. A live PID with a mismatching comm has been recycled by
// the kernel; we skip the kill but still drop temp files we own.
//
// A second pass over running QEMU processes catches the case where the
// orchestrator crashed after starting a guest but before persisting its entry:
// any qemu-system-* process with a managed guest-cid (> 2) that we don't know
// about gets terminated. Its temp files are not named by any entry, so
// sweepStaleVMFiles collects them by prefix once this returns.
func reapOrphans(table *vmtable.Store, procs []procEntry) {
	known := make(map[int]bool, len(table.List()))
	for _, entry := range table.List() {
		known[entry.PID] = true
		alive, comm := procStatus(entry.PID)
		if !alive {
			cleanupOrphanFiles(entry)
			_ = table.Remove(entry.ID)
			slog.Info("reaped orphan VM (already dead)", "vm", entry.ID, "pid", entry.PID, "cid", entry.CID)
			continue
		}
		if entry.Comm != "" && comm != "" && comm != entry.Comm {
			// PID belongs to someone else now; do not signal it.
			cleanupOrphanFiles(entry)
			_ = table.Remove(entry.ID)
			slog.Info("reaped orphan VM (pid recycled)", "vm", entry.ID, "pid", entry.PID, "recorded_comm", entry.Comm, "current_comm", comm)
			continue
		}
		terminatePID(entry.PID)
		cleanupOrphanFiles(entry)
		_ = table.Remove(entry.ID)
		slog.Warn("reaped orphan VM", "vm", entry.ID, "pid", entry.PID, "cid", entry.CID, "reason", "left over from previous orchestrator run")
	}

	// Second pass: any qemu-system process holding a managed CID that's not
	// in the table is still ours by descent (no other tool on this host uses
	// vhost-vsock-pci CIDs in our range), so reap it. Temp files are not
	// known here and will be left behind.
	for _, p := range procs {
		if known[p.pid] {
			continue
		}
		if !isQEMUComm(p.comm) {
			continue
		}
		if p.cid <= 2 {
			continue
		}
		terminatePID(p.pid)
		slog.Warn("reaped orphan VM not in table", "pid", p.pid, "cid", p.cid, "comm", p.comm)
	}
}

// procStatus reports whether pid currently exists and returns its comm.
// A pid that cannot be read is treated as gone.
func procStatus(pid int) (alive bool, comm string) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false, ""
	}
	return true, strings.TrimRight(string(data), "\n")
}

// terminatePID sends SIGTERM, waits up to 5s for the process to exit, then
// escalates to SIGKILL. Bounded so reaping cannot stall the orchestrator
// boot indefinitely on a stuck guest.
func terminatePID(pid int) {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	_ = proc.Signal(unix.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := proc.Signal(unix.Signal(0)); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = proc.Kill()
}

// cleanupOrphanFiles removes the on-disk artifacts recorded for a reaped VM.
// Best-effort: a missing file is fine, errors are swallowed because the entry
// is about to be dropped from the table either way.
func cleanupOrphanFiles(e vmtable.Entry) {
	for _, p := range []string{e.TmpDisk, e.TmpSeed, e.TmpVars, e.QMPSock} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

// procEntry is one /proc/<pid> snapshot used by orphan reaping and CID seeding.
// cid is 0 when the process is not a vhost-vsock-pci guest.
type procEntry struct {
	pid  int
	cid  uint32
	comm string
}

// walkQEMUProcs scans procRoot for numeric PID directories and returns a
// snapshot of each one with its guest-cid (if any) and comm. It is the shared
// foundation for both CID seeding and orphan reaping; both consumers filter
// the slice further. procRoot is a parameter so tests can supply a fake tree.
func walkQEMUProcs(procRoot string) []procEntry {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	var out []procEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		cid := readCIDFromCmdline(filepath.Join(procRoot, e.Name(), "cmdline"))
		comm := readComm(filepath.Join(procRoot, e.Name(), "comm"))
		if cid == 0 && !isQEMUComm(comm) {
			continue
		}
		out = append(out, procEntry{pid: pid, cid: cid, comm: comm})
	}
	return out
}

// highestCID returns the largest cid in entries, or 0 if none have one.
func highestCID(entries []procEntry) uint32 {
	var highest uint32
	for _, e := range entries {
		if e.cid > highest {
			highest = e.cid
		}
	}
	return highest
}

// scanHighestQEMUCIDFromProc is the original highest-CID helper, kept as a thin
// wrapper so existing tests in local_linux_test.go continue to assert against
// the same surface.
func scanHighestQEMUCIDFromProc(procRoot string) uint32 {
	return highestCID(walkQEMUProcs(procRoot))
}

// readComm reads /proc/<pid>/comm and returns the trimmed value. Linux
// truncates comm to 15 bytes, so callers must match by prefix rather than by
// equality with a full executable name.
func readComm(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(data), "\n")
}

// isQEMUComm reports whether comm looks like a QEMU process. Linux truncates
// /proc/<pid>/comm to 15 bytes so "qemu-system-x86_64" appears as
// "qemu-system-x86"; matching by the stable "qemu-system" prefix is robust
// across both x86_64 and aarch64 builds.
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
	args := strings.Split(string(data), "\x00")
	for _, arg := range args {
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

func findQEMU() (string, error) {
	path, err := exec.LookPath("qemu-system-x86_64")
	if err != nil {
		return "", errors.New("qemu-system-x86_64 not found in PATH")
	}
	return path, nil
}

// findOVMF searches for a matched pair of OVMF_CODE and OVMF_VARS files,
// preferring the 4M variants over legacy 2M ones.
func findOVMF() (*ovmfFirmware, error) {
	// Candidate file name pairs, ordered by preference.
	pairs := []struct{ code, vars string }{
		{"OVMF_CODE.4m.fd", "OVMF_VARS.4m.fd"},
		{"OVMF_CODE_4M.fd", "OVMF_VARS_4M.fd"},
		{"OVMF_CODE.fd", "OVMF_VARS.fd"},
	}

	for _, dir := range ovmfSearchDirs {
		for _, p := range pairs {
			code := filepath.Join(dir, p.code)
			vars := filepath.Join(dir, p.vars)
			if _, err := os.Stat(code); err != nil {
				continue
			}
			if _, err := os.Stat(vars); err != nil {
				continue
			}
			return &ovmfFirmware{codePath: code, varsPath: vars}, nil
		}
	}

	return nil, fmt.Errorf("OVMF firmware not found; searched directories: %v", ovmfSearchDirs)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			out.Close()
			os.Remove(dst)
		}
	}()

	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}
