package orchestrator_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/session"
)

// A boot that does less than the project asks for says so in the session, so
// the person who reads the job sees why it started cold or without a cache.
var _ = Describe("Boot notes in the session", func() {
	var (
		sessionMgr session.Manager
		opts       orchestrator.ServiceOpts
	)

	newOpts := func(kvarnYML string) orchestrator.ServiceOpts {
		return orchestrator.ServiceOpts{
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
		}
	}

	// runToFailure starts a job and waits until it fails, which it does
	// because the sandbox factory of each spec refuses to start a VM. It
	// returns the status line of each state change before the failure, in
	// order.
	runToFailure := func() []string {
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

		events, err := sessionMgr.Watch(context.Background(), resp.SessionId, 0)
		Expect(err).NotTo(HaveOccurred())
		var messages []string
		for ev := range events {
			// The failure repeats the last status line; it is not a line of
			// its own.
			if sc, ok := ev.Event.(session.StateChangeEvent); ok && sc.Session.State != session.StateFailed {
				messages = append(messages, sc.Session.Message)
			}
		}
		return messages
	}

	BeforeEach(func() {
		sessionMgr = session.NewManager(session.NewMemStore())
	})

	It("shows each kvarn.yml warning as a status line", func() {
		opts = newOpts("version: 1\ncache:\n  paths:\n    - /etc/app\n    - ~/.cache/app\n")
		opts.SandboxFactory = func(context.Context, sandbox.Opts) (orchestrator.Sandbox, error) {
			return nil, errors.New("this spec does not start VMs")
		}

		messages := runToFailure()
		var warnings []string
		for _, m := range messages {
			if strings.HasPrefix(m, "kvarn.yml: ") {
				warnings = append(warnings, m)
			}
		}
		Expect(warnings).To(HaveLen(1), "only the path outside the home directory is dropped: %q", messages)
		Expect(warnings[0]).To(ContainSubstring("/etc/app"))
		Expect(warnings[0]).To(ContainSubstring("not cached"))
	})

	It("shows no kvarn.yml line when the file has no warnings", func() {
		opts = newOpts("version: 1\ncache:\n  paths:\n    - ~/.cache/app\n")
		opts.SandboxFactory = func(context.Context, sandbox.Opts) (orchestrator.Sandbox, error) {
			return nil, errors.New("this spec does not start VMs")
		}

		Expect(runToFailure()).NotTo(ContainElement(HavePrefix("kvarn.yml: ")))
	})

	It("boots a repository that has no kvarn.yml", func() {
		opts = newOpts("")
		opts.ForgeTypes = map[string]forge.Forge{"mock": &mockForge{scmImpl: &mockSCM{}}}
		booted := false
		opts.SandboxFactory = func(context.Context, sandbox.Opts) (orchestrator.Sandbox, error) {
			booted = true
			return nil, errors.New("this spec does not start VMs")
		}

		Expect(runToFailure()).NotTo(ContainElement(HavePrefix("kvarn.yml: ")))
		Expect(booted).To(BeTrue(), "the job gets as far as the VM")
	})

	It("names each cache path that was not restored before the summary", func() {
		opts = newOpts("version: 1\n")
		opts.SandboxFactory = func(_ context.Context, o sandbox.Opts) (orchestrator.Sandbox, error) {
			o.OnEvent(sandbox.CacheRestoringEvent{})
			o.OnEvent(sandbox.CacheRestoredEvent{Skipped: []sandbox.CacheSkip{
				{Path: "/home/kvarn/.cache/go-build", Reason: "upload failed: connection reset"},
				{Path: "/home/kvarn/.npm", Reason: "extract failed: exit status 2"},
			}})
			return nil, errors.New("this spec does not start VMs")
		}

		messages := runToFailure()
		Expect(messages).To(ContainElements(
			"Cache path /home/kvarn/.cache/go-build not restored: upload failed: connection reset",
			"Cache path /home/kvarn/.npm not restored: extract failed: exit status 2",
			"Cache restored",
		))
		Expect(slices.Index(messages, "Cache path /home/kvarn/.npm not restored: extract failed: exit status 2")).
			To(BeNumerically("<", slices.Index(messages, "Cache restored")))
	})

	It("shows only the summary when every cache path was restored", func() {
		opts = newOpts("version: 1\n")
		opts.SandboxFactory = func(_ context.Context, o sandbox.Opts) (orchestrator.Sandbox, error) {
			o.OnEvent(sandbox.CacheRestoringEvent{})
			o.OnEvent(sandbox.CacheRestoredEvent{})
			return nil, errors.New("this spec does not start VMs")
		}

		messages := runToFailure()
		Expect(messages).To(ContainElement("Cache restored"))
		Expect(messages).NotTo(ContainElement(HavePrefix("Cache path ")))
	})
})
