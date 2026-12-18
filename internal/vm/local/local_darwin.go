//go:build darwin

package local

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/Code-Hex/vz/v3"
	"github.com/aholstenson/kvarn/internal/egress/link"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/runnerbin"
	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/disk"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/tcpip"
)

const vsockPort = 1024

// gatewayMAC is the address of the host side of every VM's link. It is fixed
// so that a restored guest, which remembers it in its neighbour cache, still
// reaches a rebuilt gateway.
const gatewayMAC = tcpip.LinkAddress("\x02\x00\x00\x00\x00\x01")

type Provider struct {
	mu  sync.Mutex
	vms map[string]*vmInstance
	// run holds the temp files of the VMs of this Provider.
	run runHolder
}

// NewProvider creates a Provider for macOS using Apple Virtualization
// Framework, and removes the VM temp files of processes that have exited.
// There are no orphan processes to stop here: a Virtualization.framework VM
// lives in the address space of the process that started it and dies with
// it. Its disk does not, so the sweep is all the cleanup there is.
func NewProvider() *Provider {
	p := &Provider{}
	if _, err := p.run.get(); err != nil {
		slog.Warn("could not create the VM run directory; the next VM tries again", "error", err)
	}
	tmp := os.TempDir()
	sweepRunDirs(tmp, time.Now(), nil)
	sweepLegacyVMFiles(tmp)
	return p
}

var (
	_ vm.Provider  = (*Provider)(nil)
	_ vm.Pauser    = (*Provider)(nil)
	_ vm.Suspender = (*Provider)(nil)
)

type vmInstance struct {
	id      string
	token   string
	machine *vz.VirtualMachine
	config  *vz.VirtualMachineConfiguration
	spec    machineSpec
	files   vmFiles
	ca      *egressproxy.CA
	console *consoleLink
	net     *hostNetwork
}

// vmFiles are the per-VM files a VM runs from. All of them are in the run
// directory of the Provider, so the startup sweep of a later process removes
// what a crash leaves behind.
type vmFiles struct {
	disk  string
	seed  string
	nvram string
}

// newVMFiles names the files of a new VM in the run directory. It creates
// none of them: the clone or copy that fills the disk must create it.
func (p *Provider) newVMFiles() (vmFiles, error) {
	run, err := p.run.get()
	if err != nil {
		return vmFiles{}, err
	}
	base := run.newVMBase()
	return vmFiles{disk: base + ".img", seed: base + ".iso", nvram: base + ".nvram"}, nil
}

func (f vmFiles) remove() {
	for _, p := range []string{f.disk, f.seed, f.nvram} {
		if p == "" {
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			slog.Warn("failed to remove temp file", "path", p, "error", err)
		}
	}
}

func (p *Provider) Name() string { return "local" }

func (p *Provider) PrepareImage(_ context.Context, base vm.BaseImage) (*vm.ProviderImage, error) {
	// Local provider uses the raw files directly — no conversion needed.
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

	log := slog.With("disk", base.DiskImagePath)

	var (
		files   vmFiles
		console *consoleLink
		hostNet *hostNetwork
		success bool
	)
	defer func() {
		if success {
			return
		}
		if console != nil {
			console.Close()
		}
		if hostNet != nil {
			hostNet.Close()
		}
		files.remove()
	}()

	// Verify disk image exists.
	info, err := os.Stat(base.DiskImagePath)
	if err != nil {
		return nil, nil, fmt.Errorf("disk image path %q: %w", base.DiskImagePath, err)
	}
	log.Info("image file", "file", "disk", "size", info.Size())

	// Give this VM its own raw disk.
	files, err = p.newVMFiles()
	if err != nil {
		return nil, nil, err
	}
	if err := materializeDisk(base.DiskImagePath, files.disk); err != nil {
		return nil, nil, err
	}

	// Resize disk to requested size (or default).
	diskSize := opts.DiskSizeBytes
	if diskSize == 0 {
		diskSize = project.DefaultDiskSize
	}
	if err := disk.ResizeDisk(files.disk, diskSize); err != nil {
		return nil, nil, fmt.Errorf("resize disk: %w", err)
	}
	token := opts.Token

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

	spec := machineSpec{
		CPUs:          opts.CPUs,
		MemoryBytes:   opts.MemoryBytes,
		DiskSizeBytes: diskSize,
		VsockPort:     vsockPort,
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
	if opts.Network.GitHandler != nil && opts.Network.GitPort != 0 {
		spec.GitPort = opts.Network.GitPort
	}

	mac, err := vz.NewRandomLocallyAdministeredMACAddress()
	if err != nil {
		return nil, nil, fmt.Errorf("create MAC address: %w", err)
	}
	spec.MAC = mac.String()

	// An explicit machine identifier is what lets a later restore match this
	// configuration. Without one, the VM still boots but cannot be saved.
	if id, err := vz.NewGenericMachineIdentifier(); err == nil {
		spec.MachineID = id.DataRepresentation()
	} else {
		log.Warn("could not create a machine identifier; this VM cannot be suspended", "error", err)
	}

	// Create cloud-init seed disk with per-VM token, vsock port, and the
	// runner binary the in-VM setup script stages.
	cloudInit := disk.CloudInitOpts{
		Token:                     token,
		VsockPort:                 spec.VsockPort,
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
	if err := disk.CreateCloudInitDisk(files.seed, cloudInit); err != nil {
		return nil, nil, fmt.Errorf("create cloud-init seed disk: %w", err)
	}

	// Bring up the userspace netstack and proxy so they are ready before
	// the VM starts emitting frames.
	hostNet, err = startHostNetwork(ca, opts.Network)
	if err != nil {
		return nil, nil, err
	}

	console, err = startConsole(opts.OnConsoleOutput)
	if err != nil {
		return nil, nil, err
	}

	config, err := buildConfig(spec, files, true, hostNet.vmFile, console.vmFile)
	if err != nil {
		return nil, nil, err
	}

	log.Info("VM config validated, creating VM", "cpus", spec.CPUs, "memory", spec.MemoryBytes, "diskSize", diskSize)

	machine, err := vz.NewVirtualMachine(config)
	if err != nil {
		return nil, nil, fmt.Errorf("create VM: %w", err)
	}

	log.Info("VM created", "state", machine.State(), "canStart", machine.CanStart())
	watchState(log, machine)

	if err := machine.Start(); err != nil {
		log.Error("VM failed to start", "state", machine.State(), "error", err)
		return nil, nil, fmt.Errorf("start VM: %w", err)
	}

	log.Info("VM started", "state", machine.State())

	listener, err := listenRunner(machine, spec.VsockPort)
	if err != nil {
		_ = machine.Stop()
		return nil, nil, err
	}

	id := fmt.Sprintf("local-%d", time.Now().UnixNano())
	inst := &vmInstance{
		id:      id,
		token:   token,
		machine: machine,
		config:  config,
		spec:    spec,
		files:   files,
		ca:      ca,
		console: console,
		net:     hostNet,
	}
	p.mu.Lock()
	if p.vms == nil {
		p.vms = make(map[string]*vmInstance)
	}
	p.vms[id] = inst
	p.mu.Unlock()

	slog.Info("local VM started", "vm", id)

	success = true
	return inst.vm(), runnerConn(listener), nil
}

func (inst *vmInstance) vm() *vm.VM {
	return &vm.VM{
		ID:         inst.id,
		Token:      inst.token,
		ProxyCAPEM: inst.ca.CertPEM(),
		DialGuest:  inst.net.network.DialGuest,
	}
}

func runnerConn(listener net.Listener) *vm.RunnerConn {
	return &vm.RunnerConn{
		Listener: listener,
		// vz does not surface the guest CID on accepted connections, so
		// leave ExpectedPeerCID at 0 and let the dispatch wrapper use
		// trust-on-first-use to bind the runner to its first peer.
		ExpectedPeerCID: 0,
	}
}

// listenRunner listens on the VM's vsock device for the runner to connect.
func listenRunner(machine *vz.VirtualMachine, port uint32) (net.Listener, error) {
	socketDevices := machine.SocketDevices()
	if len(socketDevices) == 0 {
		return nil, errors.New("no socket devices found on VM")
	}
	listener, err := socketDevices[0].Listen(port)
	if err != nil {
		return nil, fmt.Errorf("vsock listen: %w", err)
	}
	return listener, nil
}

// watchState logs state changes in the background for diagnostics.
func watchState(log *slog.Logger, machine *vz.VirtualMachine) {
	go func() {
		for state := range machine.StateChangedNotify() {
			log.Info("VM state changed", "state", state)
		}
	}()
}

// buildConfig builds the VM configuration from spec. Create and Resume both
// use it, because a restore succeeds only into a configuration that matches
// the saved one device for device.
//
// Every device here can be saved and restored. That rules out two otherwise
// natural choices for the serial console: a /dev/null read handle makes a
// save fail with "permission denied", and a pipe makes a restore fail the same
// way. A socket pair works for both.
func buildConfig(spec machineSpec, files vmFiles, createNVRAM bool, netFile, consoleFile *os.File) (*vz.VirtualMachineConfiguration, error) {
	var storeOpts []vz.NewEFIVariableStoreOption
	if createNVRAM {
		storeOpts = append(storeOpts, vz.WithCreatingEFIVariableStore())
	}
	efiStore, err := vz.NewEFIVariableStore(files.nvram, storeOpts...)
	if err != nil {
		return nil, fmt.Errorf("create EFI variable store: %w", err)
	}

	bootLoader, err := vz.NewEFIBootLoader(vz.WithEFIVariableStore(efiStore))
	if err != nil {
		return nil, fmt.Errorf("create EFI boot loader: %w", err)
	}

	config, err := vz.NewVirtualMachineConfiguration(bootLoader, spec.CPUs, spec.MemoryBytes)
	if err != nil {
		return nil, fmt.Errorf("create VM config: %w", err)
	}

	if len(spec.MachineID) > 0 {
		machineID, err := vz.NewGenericMachineIdentifierWithData(spec.MachineID)
		if err != nil {
			return nil, fmt.Errorf("load machine identifier: %w", err)
		}
		platform, err := vz.NewGenericPlatformConfiguration(vz.WithGenericMachineIdentifier(machineID))
		if err != nil {
			return nil, fmt.Errorf("create platform config: %w", err)
		}
		config.SetPlatformVirtualMachineConfiguration(platform)
	}

	// Disk attachment — use cached mode to avoid disk corruption on ARM Macs
	diskAttachment, err := vz.NewDiskImageStorageDeviceAttachmentWithCacheAndSync(files.disk, false, vz.DiskImageCachingModeCached, vz.DiskImageSynchronizationModeFsync)
	if err != nil {
		return nil, fmt.Errorf("create disk attachment: %w", err)
	}
	blockDevice, err := vz.NewVirtioBlockDeviceConfiguration(diskAttachment)
	if err != nil {
		return nil, fmt.Errorf("create block device: %w", err)
	}

	// Cloud-init seed disk (read-only).
	seedAttachment, err := vz.NewDiskImageStorageDeviceAttachment(files.seed, true)
	if err != nil {
		return nil, fmt.Errorf("create seed disk attachment: %w", err)
	}
	seedDevice, err := vz.NewVirtioBlockDeviceConfiguration(seedAttachment)
	if err != nil {
		return nil, fmt.Errorf("create seed block device: %w", err)
	}

	config.SetStorageDevicesVirtualMachineConfiguration([]vz.StorageDeviceConfiguration{blockDevice, seedDevice})

	// Userspace network: a SOCK_DGRAM socketpair carries raw ethernet
	// frames between vz and our gvisor netstack. The orchestrator owns
	// the entire L3 fabric the VM sees, so the egress proxy is the only
	// reachable network endpoint.
	netAttachment, err := vz.NewFileHandleNetworkDeviceAttachment(netFile)
	if err != nil {
		return nil, fmt.Errorf("create file handle attachment: %w", err)
	}
	networkDevice, err := vz.NewVirtioNetworkDeviceConfiguration(netAttachment)
	if err != nil {
		return nil, fmt.Errorf("create network device: %w", err)
	}
	hw, err := net.ParseMAC(spec.MAC)
	if err != nil {
		return nil, fmt.Errorf("parse MAC address: %w", err)
	}
	mac, err := vz.NewMACAddress(hw)
	if err != nil {
		return nil, fmt.Errorf("create MAC address: %w", err)
	}
	networkDevice.SetMACAddress(mac)
	config.SetNetworkDevicesVirtualMachineConfiguration([]*vz.VirtioNetworkDeviceConfiguration{networkDevice})

	// Vsock device for runner communication.
	vsockDevice, err := vz.NewVirtioSocketDeviceConfiguration()
	if err != nil {
		return nil, fmt.Errorf("create vsock device: %w", err)
	}
	config.SetSocketDevicesVirtualMachineConfiguration([]vz.SocketDeviceConfiguration{vsockDevice})

	// Serial console — always attached so boot diagnostics are available.
	serialAttachment, err := vz.NewFileHandleSerialPortAttachment(consoleFile, consoleFile)
	if err != nil {
		return nil, fmt.Errorf("create serial attachment: %w", err)
	}
	consoleConfig, err := vz.NewVirtioConsoleDeviceSerialPortConfiguration(serialAttachment)
	if err != nil {
		return nil, fmt.Errorf("create console config: %w", err)
	}
	config.SetSerialPortsVirtualMachineConfiguration([]*vz.VirtioConsoleDeviceSerialPortConfiguration{consoleConfig})

	valid, err := config.Validate()
	if err != nil || !valid {
		return nil, fmt.Errorf("invalid VM config: %w", err)
	}
	return config, nil
}

// hostNetwork is the host side of one VM's network: the netstack the guest
// NIC is wired to, the DNS forwarder in it, and the egress proxy and caches
// bound on the gateway.
type hostNetwork struct {
	network *link.Network
	cancel  context.CancelFunc
	// vmFile is the socket pair end that the VM's NIC attachment uses.
	vmFile   *os.File
	hostFile *os.File
}

// startHostNetwork brings up the host side of a VM's network. Every value
// the guest can see — the gateway address and MAC, the DNS forwarder, the
// proxy CA — is fixed or comes from the arguments, so a call with the same
// CA gives a restored guest the same network it was saved with.
func startHostNetwork(ca *egressproxy.CA, cfg vm.NetworkConfig) (_ *hostNetwork, err error) {
	hostFile, vmFile, err := link.CreateSocketPair()
	if err != nil {
		return nil, fmt.Errorf("create network socket pair: %w", err)
	}
	h := &hostNetwork{hostFile: hostFile, vmFile: vmFile}
	defer func() {
		if err != nil {
			h.Close()
		}
	}()

	rw := link.NewSocketPairFrameRW(hostFile)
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

func (h *hostNetwork) Close() {
	if h.cancel != nil {
		h.cancel()
	}
	if h.network != nil {
		h.network.Close()
	}
	h.hostFile.Close()
	h.vmFile.Close()
}

// consoleLink carries the guest serial console to the host over a socket
// pair: vz reads and writes vmFile, and a goroutine reads hostFile.
type consoleLink struct {
	vmFile   *os.File
	hostFile *os.File
}

func startConsole(onOutput func(string)) (*consoleLink, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, fmt.Errorf("create serial socket pair: %w", err)
	}
	unix.CloseOnExec(fds[0])
	unix.CloseOnExec(fds[1])
	c := &consoleLink{
		hostFile: os.NewFile(uintptr(fds[0]), "kvarn-vm-console-host"),
		vmFile:   os.NewFile(uintptr(fds[1]), "kvarn-vm-console-vm"),
	}

	go func() {
		scanner := bufio.NewScanner(c.hostFile)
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
	return c, nil
}

func (c *consoleLink) Close() {
	c.vmFile.Close()
	c.hostFile.Close()
}

// materializeDisk writes the per-VM boot disk at dst from the qcow2 image at
// src. It clones the cached raw copy of that image, which APFS does
// copy-on-write, so booting a VM neither waits for a multi-gigabyte copy nor
// occupies the space for one.
//
// Cloning needs both files on the same APFS volume and a writable cache. Where
// that does not hold — another filesystem, or a cache dir this process cannot
// write — it converts the image directly instead: slower and a full copy, but
// the VM still boots.
func materializeDisk(src, dst string) error {
	raw, err := vm.EnsureRawDiskImage(src)
	if err != nil {
		slog.Warn("could not cache a raw disk image; copying the image for this VM", "error", err)
		return convertDisk(src, dst)
	}

	if err := disk.CloneFile(raw, dst); err != nil {
		slog.Warn("could not clone the raw disk image; copying the image for this VM", "error", err)
		return convertDisk(src, dst)
	}
	return nil
}

func convertDisk(src, dst string) error {
	if err := disk.ConvertQcow2ToRaw(src, dst); err != nil {
		return fmt.Errorf("convert disk image: %w", err)
	}
	return nil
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

// take removes the instance with id from the table and returns it, so that
// no other call can act on the VM while the caller tears it down.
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

// put returns an instance to the table after an operation on it failed
// without harm.
func (p *Provider) put(inst *vmInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.vms == nil {
		p.vms = make(map[string]*vmInstance)
	}
	p.vms[inst.id] = inst
}

func (p *Provider) Destroy(_ context.Context, id string) error {
	inst, err := p.take(id)
	if err != nil {
		return err
	}
	inst.stop()
	inst.release()
	inst.files.remove()
	slog.Info("local VM destroyed", "vm", id)
	return nil
}

// stop stops the VM. vz refuses to stop a VM that is not running or paused,
// which leaves nothing to stop.
func (inst *vmInstance) stop() {
	if !inst.machine.CanStop() {
		return
	}
	if err := inst.machine.Stop(); err != nil {
		slog.Warn("failed to stop VM", "vm", inst.id, "error", err)
	}
}

// release closes the host side of the VM: its network and its console.
func (inst *vmInstance) release() {
	inst.net.Close()
	inst.console.Close()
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
