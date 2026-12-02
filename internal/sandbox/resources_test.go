package sandbox_test

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/vm"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// sizeRecordingProvider records the VM request of each Create call and
// refuses to start the VM, because only the request is of interest.
type sizeRecordingProvider struct {
	mu       sync.Mutex
	requests []vm.CreateOpts
}

func (p *sizeRecordingProvider) Name() string { return "size-test" }

func (p *sizeRecordingProvider) PrepareImage(context.Context, vm.BaseImage) (*vm.ProviderImage, error) {
	return &vm.ProviderImage{}, nil
}

func (p *sizeRecordingProvider) Create(_ context.Context, opts vm.CreateOpts) (*vm.VM, *vm.RunnerConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, opts)
	return nil, nil, errors.New("this provider does not start VMs")
}

func (p *sizeRecordingProvider) Destroy(context.Context, string) error  { return nil }
func (p *sizeRecordingProvider) List(context.Context) ([]*vm.VM, error) { return nil, nil }

func (p *sizeRecordingProvider) firstRequest() vm.CreateOpts {
	GinkgoHelper()
	p.mu.Lock()
	defer p.mu.Unlock()
	Expect(p.requests).NotTo(BeEmpty())
	return p.requests[0]
}

var _ = Describe("VM size", func() {
	const gib = 1024 * 1024 * 1024

	var provider *sizeRecordingProvider

	BeforeEach(func() {
		DeferCleanup(sandbox.SetBootRetryForTest(nil, 100*time.Millisecond))
		provider = &sizeRecordingProvider{}
	})

	start := func(createOpts vm.CreateOpts, cfg *project.Config) vm.CreateOpts {
		GinkgoHelper()
		_, err := sandbox.Start(context.Background(), sandbox.Opts{
			Provider:   provider,
			CreateOpts: createOpts,
			Config:     cfg,
		})
		Expect(err).To(HaveOccurred())
		return provider.firstRequest()
	}

	It("takes the size from kvarn.yml when the caller sets none", func() {
		got := start(vm.CreateOpts{}, &project.Config{VM: project.VM{CPUs: 4, Memory: "6G", Disk: "20G"}})

		Expect(got.CPUs).To(Equal(uint(4)))
		Expect(got.MemoryBytes).To(Equal(uint64(6 * gib)))
		Expect(got.DiskSizeBytes).To(Equal(int64(20 * gib)))
	})

	It("keeps a size the caller set, also when kvarn.yml asks for more", func() {
		got := start(
			vm.CreateOpts{CPUs: 2, MemoryBytes: 2 * gib, DiskSizeBytes: 8 * gib},
			&project.Config{VM: project.VM{CPUs: 8, Memory: "16G", Disk: "64G"}},
		)

		Expect(got.CPUs).To(Equal(uint(2)))
		Expect(got.MemoryBytes).To(Equal(uint64(2 * gib)))
		Expect(got.DiskSizeBytes).To(Equal(int64(8 * gib)))
	})

	It("fills only the resources the caller left at zero", func() {
		got := start(
			vm.CreateOpts{MemoryBytes: 2 * gib},
			&project.Config{VM: project.VM{CPUs: 8, Memory: "16G", Disk: "64G"}},
		)

		Expect(got.CPUs).To(Equal(uint(8)))
		Expect(got.MemoryBytes).To(Equal(uint64(2 * gib)))
		Expect(got.DiskSizeBytes).To(Equal(int64(64 * gib)))
	})
})
