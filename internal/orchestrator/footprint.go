package orchestrator

import (
	projconfig "github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/vm"
)

// vmFootprint is the size of one VM. The orchestrator calculates it one time
// per boot, leases it from the scheduler and creates the VM with it. Both
// sides read the same value, so the scheduler counts what the VM really uses.
type vmFootprint struct {
	cpus      uint
	memBytes  uint64
	diskBytes int64
}

// runFootprint is the size of a job or chat VM: the kvarn.yml resources, and
// the built-in default for each resource that kvarn.yml leaves out.
func runFootprint(cfg *projconfig.Config) vmFootprint {
	var f vmFootprint
	if cfg != nil {
		f = vmFootprint{cpus: cfg.CPUs(), memBytes: cfg.MemoryBytes(), diskBytes: cfg.DiskSizeBytes()}
	}
	if f.cpus == 0 {
		f.cpus = projconfig.DefaultCPUs
	}
	if f.memBytes == 0 {
		f.memBytes = projconfig.DefaultMemory
	}
	if f.diskBytes == 0 {
		f.diskBytes = projconfig.DefaultDiskSize
	}
	return f
}

// previewFootprint is the size of a branch preview VM: the run footprint,
// lowered to the operator's preview ceilings. A preview runs for hours rather
// than minutes, so the memory and disk that are reasonable for a job are not
// automatically reasonable here.
func (s *Service) previewFootprint(cfg *projconfig.Config) vmFootprint {
	f := runFootprint(cfg)
	if s.previews == nil {
		return f
	}
	if capMem := s.previews.policy.MaxMemoryBytes; capMem > 0 && f.memBytes > capMem {
		f.memBytes = capMem
	}
	if capDisk := s.previews.policy.MaxDiskBytes; capDisk > 0 && f.diskBytes > capDisk {
		f.diskBytes = capDisk
	}
	return f
}

// applyTo writes the footprint into the VM request. sandbox.Start keeps
// resources that the caller set, so the VM gets this size and not the
// kvarn.yml values again.
func (f vmFootprint) applyTo(opts *vm.CreateOpts) {
	opts.CPUs = f.cpus
	opts.MemoryBytes = f.memBytes
	opts.DiskSizeBytes = f.diskBytes
}
