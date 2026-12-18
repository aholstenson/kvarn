package orchestrator_test

import (
	"os"
	"path/filepath"

	orchcfg "github.com/aholstenson/kvarn/internal/config/orchestrator"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Orchestrator config Load", func() {
	It("returns an empty config when the file does not exist", func() {
		cfg, err := orchcfg.Load(filepath.Join(GinkgoT().TempDir(), "missing.toml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg).NotTo(BeNil())
		Expect(cfg.Scheduler.CPUs).To(BeNil())
		Expect(cfg.Scheduler.Memory).To(BeEmpty())
		Expect(cfg.Scheduler.Disk).To(BeEmpty())
		Expect(cfg.Scheduler.CPUOvercommit).To(BeNil())
	})

	It("parses every scheduler field", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "orchestrator.toml")
		Expect(os.WriteFile(path, []byte(`
[scheduler]
cpus = 8
memory = "32G"
disk = "200G"
cpu_overcommit = 1.5
max_vm_lifetime = "4h"
`), 0644)).To(Succeed())

		cfg, err := orchcfg.Load(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Scheduler.CPUs).NotTo(BeNil())
		Expect(*cfg.Scheduler.CPUs).To(Equal(uint(8)))
		Expect(cfg.Scheduler.Memory).To(Equal("32G"))
		Expect(cfg.Scheduler.Disk).To(Equal("200G"))
		Expect(cfg.Scheduler.CPUOvercommit).NotTo(BeNil())
		Expect(*cfg.Scheduler.CPUOvercommit).To(Equal(1.5))
		Expect(cfg.Scheduler.MaxVMLifetime).To(Equal("4h"))
	})

	It("parses every repos field", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "orchestrator.toml")
		Expect(os.WriteFile(path, []byte(`
[repos]
enabled = true
dir = "/srv/kvarn/repos"
prefetch = false
prefetch_interval = "10m"
mirror_depth = 50
branch_retention = "168h"
global_bytes = "20G"
`), 0644)).To(Succeed())

		cfg, err := orchcfg.Load(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Repos.Enabled).NotTo(BeNil())
		Expect(*cfg.Repos.Enabled).To(BeTrue())
		Expect(cfg.Repos.Dir).To(Equal("/srv/kvarn/repos"))
		Expect(cfg.Repos.Prefetch).NotTo(BeNil())
		Expect(*cfg.Repos.Prefetch).To(BeFalse())
		Expect(cfg.Repos.PrefetchInterval).To(Equal("10m"))
		Expect(cfg.Repos.MirrorDepth).NotTo(BeNil())
		Expect(*cfg.Repos.MirrorDepth).To(Equal(50))
		Expect(cfg.Repos.BranchRetention).To(Equal("168h"))
		Expect(cfg.Repos.GlobalBytes).To(Equal("20G"))
	})

	It("parses every nix-cache field", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "orchestrator.toml")
		Expect(os.WriteFile(path, []byte(`
[nix-cache]
enabled = false
listen_addr = "10.0.2.1:5555"
global_bytes = "5G"
upstreams = ["https://cache.nixos.org", "https://nix-community.cachix.org"]
trusted_public_keys = ["nix-community.cachix.org-1:mB9FSh9qf2dCimDSUo8Zy7bkq5CX+/rkCWyvRCYg3Fs="]
`), 0644)).To(Succeed())

		cfg, err := orchcfg.Load(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.NixCache.Enabled).NotTo(BeNil())
		Expect(*cfg.NixCache.Enabled).To(BeFalse())
		Expect(cfg.NixCache.ListenAddr).To(Equal("10.0.2.1:5555"))
		Expect(cfg.NixCache.GlobalBytes).To(Equal("5G"))
		Expect(cfg.NixCache.Upstreams).To(Equal([]string{"https://cache.nixos.org", "https://nix-community.cachix.org"}))
		Expect(cfg.NixCache.TrustedPublicKeys).To(HaveLen(1))
	})

	It("leaves nix-cache unset when the table is absent", func() {
		cfg, err := orchcfg.Load(filepath.Join(GinkgoT().TempDir(), "missing.toml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.NixCache.Enabled).To(BeNil())
		Expect(cfg.NixCache.Upstreams).To(BeEmpty())
	})

	It("leaves repos unset when the table is absent", func() {
		cfg, err := orchcfg.Load(filepath.Join(GinkgoT().TempDir(), "missing.toml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Repos.Enabled).To(BeNil())
		Expect(cfg.Repos.Prefetch).To(BeNil())
		Expect(cfg.Repos.MirrorDepth).To(BeNil())
		Expect(cfg.Repos.Dir).To(BeEmpty())
	})

	It("parses every guest_git field", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "orchestrator.toml")
		Expect(os.WriteFile(path, []byte(`
[guest_git]
allow_submodule_changes = true
allow_other_identities = false
allow_all_branches = true
max_export_size = "512M"
`), 0644)).To(Succeed())

		cfg, err := orchcfg.Load(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GuestGit.AllowSubmoduleChanges).To(HaveValue(BeTrue()))
		Expect(cfg.GuestGit.AllowOtherIdentities).To(HaveValue(BeFalse()))
		Expect(cfg.GuestGit.AllowAllBranches).To(HaveValue(BeTrue()))
		Expect(cfg.GuestGit.MaxExportBytes()).To(Equal(int64(512 << 20)))
	})

	It("leaves guest_git unset and uses 1GiB when the table is absent", func() {
		cfg, err := orchcfg.Load(filepath.Join(GinkgoT().TempDir(), "missing.toml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.GuestGit.AllowSubmoduleChanges).To(BeNil())
		Expect(cfg.GuestGit.AllowOtherIdentities).To(BeNil())
		Expect(cfg.GuestGit.AllowAllBranches).To(BeNil())
		Expect(cfg.GuestGit.MaxExportBytes()).To(Equal(int64(1 << 30)))
	})

	DescribeTable("refuses a max_export_size that is not a positive size",
		func(size string) {
			dir := GinkgoT().TempDir()
			path := filepath.Join(dir, "orchestrator.toml")
			Expect(os.WriteFile(path, []byte("[guest_git]\nmax_export_size = \""+size+"\"\n"), 0644)).To(Succeed())

			_, err := orchcfg.Load(path)
			Expect(err).To(MatchError(ContainSubstring("guest_git.max_export_size")))
		},
		Entry("no unit", "100"),
		Entry("unknown unit", "1TB"),
		Entry("zero", "0G"),
		Entry("not a number", "big"),
	)

	It("returns parse errors with the path attached", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "orchestrator.toml")
		Expect(os.WriteFile(path, []byte("this = is not = valid"), 0644)).To(Succeed())

		_, err := orchcfg.Load(path)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(path))
	})

	It("treats an empty file as all-unset", func() {
		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "orchestrator.toml")
		Expect(os.WriteFile(path, []byte{}, 0644)).To(Succeed())

		cfg, err := orchcfg.Load(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Scheduler.CPUs).To(BeNil())
		Expect(cfg.Scheduler.CPUOvercommit).To(BeNil())
	})
})
