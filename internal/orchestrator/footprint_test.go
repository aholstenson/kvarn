package orchestrator_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
)

// The scheduler leases a VM's size before the VM boots. These specs hold the
// two together: the size the VM is created with must be the size the lease
// counts, or the host is overcommitted while the scheduler shows free capacity.
var _ = Describe("VM size and capacity lease", func() {
	const gib = 1024 * 1024 * 1024

	// kvarnYML asks for more than the preview ceilings below allow.
	const kvarnYML = `vm:
  cpus: 4
  memory: 12G
  disk: 40G
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web, run: npm start }
`

	// sizeAtBoot is the VM request, sized by the same rule sandbox.Start
	// uses, and the scheduler's used capacity at the moment the sandbox is
	// created, while the boot holds its lease.
	type sizeAtBoot struct {
		create vm.CreateOpts
		used   scheduler.Capacity
	}

	var (
		sched      *scheduler.Scheduler
		sessionMgr session.Manager
		opts       orchestrator.ServiceOpts

		mu    sync.Mutex
		boots []sizeAtBoot
	)

	record := func(o sandbox.Opts) {
		used, _, _ := sched.Snapshot()
		mu.Lock()
		defer mu.Unlock()
		boots = append(boots, sizeAtBoot{create: o.SizedCreateOpts(), used: used})
	}

	recorded := func() []sizeAtBoot {
		mu.Lock()
		defer mu.Unlock()
		return append([]sizeAtBoot(nil), boots...)
	}

	BeforeEach(func() {
		boots = nil
		sched = scheduler.New(scheduler.Options{Total: scheduler.Capacity{
			CPUMillis: 16 * 1000,
			MemBytes:  64 * gib,
			DiskBytes: 256 * gib,
		}})
		sessionMgr = session.NewManager(session.NewMemStore())
		opts = orchestrator.ServiceOpts{
			CreateOpts: vm.CreateOpts{},
			ProjectStore: &memProjectStore{projects: map[string]*project.Project{
				"test-project": {
					Name:          "test-project",
					RepoURL:       filepath.Join(GinkgoT().TempDir(), "repo.git"),
					DefaultBranch: "main",
					Forge:         "test-forge",
				},
			}},
			ForgeConfigStore: &memForgeConfigStore{configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {Name: "test-forge", Type: "mock"},
			}},
			ForgeTypes: map[string]forge.Forge{
				"mock": &mockForge{scmImpl: &mockSCM{files: map[string][]byte{"kvarn.yml": []byte(kvarnYML)}}},
			},
			SessionMgr: sessionMgr,
			Scheduler:  sched,
		}
	})

	It("boots a branch preview with the operator's ceilings that the lease counts", func() {
		opts.PreviewStore = preview.NewMemStore()
		opts.PreviewPolicy = orchestrator.PreviewPolicy{
			Domain:         "preview.example.com",
			MaxMemoryBytes: 2 * gib,
			MaxDiskBytes:   8 * gib,
		}
		svc := orchestrator.NewServiceWithOpts(opts)
		DeferCleanup(func() { svc.Shutdown(context.Background()) })
		svc.RecordPreviewBootsForTest(record)

		err := svc.BootPreviewForTest(context.Background(), "test-project", "main")
		Expect(errors.Is(err, orchestrator.ErrPreviewBootRecorded)).To(BeTrue(), "boot error: %v", err)

		got := recorded()
		Expect(got).To(HaveLen(1))
		create := got[0].create
		Expect(create.CPUs).To(Equal(uint(4)), "no CPU ceiling is set, so kvarn.yml decides")
		Expect(create.MemoryBytes).To(Equal(uint64(2*gib)), "memory is lowered to the ceiling")
		Expect(create.DiskSizeBytes).To(Equal(int64(8*gib)), "disk is lowered to the ceiling")

		Expect(got[0].used).To(Equal(scheduler.Capacity{
			CPUMillis: uint64(create.CPUs) * 1000,
			MemBytes:  create.MemoryBytes,
			DiskBytes: uint64(create.DiskSizeBytes),
		}), "the lease counts the size the VM is created with")

		used, _, _ := sched.Snapshot()
		Expect(used).To(Equal(scheduler.Capacity{}), "a failed boot gives its lease back")
	})

	It("boots a job VM with the kvarn.yml size that the lease counts", func() {
		opts.SandboxFactory = func(_ context.Context, o sandbox.Opts) (orchestrator.Sandbox, error) {
			record(o)
			return nil, errors.New("this spec does not start VMs")
		}
		svc := orchestrator.NewServiceWithOpts(opts)
		DeferCleanup(func() { svc.Shutdown(context.Background()) })

		resp, err := svc.StartJob(context.Background(), &v1.StartJobRequest{
			Project: "test-project",
			Prompt:  "do the thing",
		})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() session.State {
			s, err := sessionMgr.Get(context.Background(), resp.SessionId)
			if err != nil {
				return ""
			}
			return s.State
		}).Should(Equal(session.StateFailed))

		got := recorded()
		Expect(got).To(HaveLen(1))
		create := got[0].create
		Expect(create.CPUs).To(Equal(uint(4)))
		Expect(create.MemoryBytes).To(Equal(uint64(12 * gib)))
		Expect(create.DiskSizeBytes).To(Equal(int64(40 * gib)))
		Expect(got[0].used).To(Equal(scheduler.Capacity{
			CPUMillis: uint64(create.CPUs) * 1000,
			MemBytes:  create.MemoryBytes,
			DiskBytes: uint64(create.DiskSizeBytes),
		}))
	})
})
