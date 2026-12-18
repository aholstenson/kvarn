package project_test

import (
	"os"
	"path/filepath"

	"github.com/aholstenson/kvarn/internal/agent/coding"
	"github.com/aholstenson/kvarn/internal/project"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Load", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("returns nil when no config file exists", func() {
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg).To(BeNil())
	})

	It("finds kvarn.yml", func() {
		writeYAML(dir, "kvarn.yml", validConfig())
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg).NotTo(BeNil())
	})

	It("finds .kvarn.yaml as last priority", func() {
		writeYAML(dir, ".kvarn.yaml", validConfig())
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg).NotTo(BeNil())
	})

	It("prioritizes kvarn.yml over kvarn.yaml", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: from-yml
      run: echo yml
`)
		writeYAML(dir, "kvarn.yaml", `
setup:
  steps:
    - name: from-yaml
      run: echo yaml
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Setup.Steps[0].Name).To(Equal("from-yml"))
	})

	It("prioritizes kvarn.yaml over .kvarn.yml", func() {
		writeYAML(dir, "kvarn.yaml", `
setup:
  steps:
    - name: from-yaml
      run: echo yaml
`)
		writeYAML(dir, ".kvarn.yml", `
setup:
  steps:
    - name: from-dot-yml
      run: echo dot-yml
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Setup.Steps[0].Name).To(Equal("from-yaml"))
	})

	It("returns error on malformed YAML", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: [invalid
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
	})

	It("returns error when step has empty name", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: ""
      run: echo hello
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty name"))
	})

	It("returns error when step has empty run", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install deps
      run: ""
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty run"))
	})

	It("returns error when step has absolute working_dir", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install deps
      run: npm install
      working_dir: /absolute/path
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("absolute working_dir"))
	})

	It("parses all fields correctly in a full round-trip", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install dependencies
      run: npm install
      working_dir: frontend
  health_checks:
    - name: DB reachable
      run: pg_isready -h localhost

validation:
  required:
    - name: Backend tests
      run: php bin/phpunit --testdox
      working_dir: backend
      paths:
        - "backend/**/*.php"
        - "backend/**/*.yaml"
  advisory:
    - name: Lint
      run: npm run lint
      paths:
        - "frontend/**"

modes:
  review-pr:
    description: Review an open pull request.
    extends: review
    start: pull-request
    deliver:
      - pr-comment
    context:
      - pr-metadata
      - pr-diff
    prompt: |
      Hold the change to the house style.
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())

		Expect(cfg.Setup.Steps).To(HaveLen(1))
		Expect(cfg.Setup.Steps[0].Name).To(Equal("Install dependencies"))
		Expect(cfg.Setup.Steps[0].Run).To(Equal("npm install"))
		Expect(cfg.Setup.Steps[0].WorkingDir).To(Equal("frontend"))

		Expect(cfg.Setup.HealthChecks).To(HaveLen(1))
		Expect(cfg.Setup.HealthChecks[0].Name).To(Equal("DB reachable"))

		Expect(cfg.Validation.Required).To(HaveLen(1))
		Expect(cfg.Validation.Required[0].Name).To(Equal("Backend tests"))
		Expect(cfg.Validation.Required[0].WorkingDir).To(Equal("backend"))
		Expect(cfg.Validation.Required[0].Paths).To(Equal([]string{"backend/**/*.php", "backend/**/*.yaml"}))

		Expect(cfg.Validation.Advisory).To(HaveLen(1))
		Expect(cfg.Validation.Advisory[0].Name).To(Equal("Lint"))
		Expect(cfg.Validation.Advisory[0].Paths).To(Equal([]string{"frontend/**"}))

		Expect(cfg.Modes).To(HaveLen(1))
		Expect(cfg.Modes["review-pr"].Extends).To(Equal("review"))
		Expect(cfg.Modes["review-pr"].Start).To(Equal("pull-request"))
		Expect(cfg.Modes["review-pr"].Deliver).To(Equal([]string{"pr-comment"}))
		Expect(cfg.Modes["review-pr"].Context).To(Equal([]string{"pr-metadata", "pr-diff"}))
		Expect(cfg.Modes["review-pr"].Prompt).To(ContainSubstring("Hold the change to the house style"))
	})
})

var _ = Describe("Step retry", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("parses retry field on a setup step", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install deps
      run: npm install
      retry: 3
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Setup.Steps[0].Retry).To(Equal(uint(3)))
	})

	It("accepts retry: 0 (no-op, same as omitting the field)", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install deps
      run: npm install
      retry: 0
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Setup.Steps[0].Retry).To(Equal(uint(0)))
	})

	It("accepts retry at the maximum of 10", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install deps
      run: npm install
      retry: 10
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Setup.Steps[0].Retry).To(Equal(uint(10)))
	})

	It("rejects retry above the maximum", func() {
		writeYAML(dir, "kvarn.yml", `
setup:
  steps:
    - name: Install deps
      run: npm install
      retry: 11
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("exceeds maximum"))
	})
})
var _ = Describe("VM disk size", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("parses disk size in G", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  disk: "8G"
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DiskSizeBytes()).To(Equal(int64(8 * 1024 * 1024 * 1024)))
	})

	It("parses disk size in GiB", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  disk: "8GiB"
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DiskSizeBytes()).To(Equal(int64(8 * 1024 * 1024 * 1024)))
	})

	It("parses disk size in M", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  disk: "8192M"
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DiskSizeBytes()).To(Equal(int64(8192 * 1024 * 1024)))
	})

	It("returns 0 when vm.disk is not set", func() {
		writeYAML(dir, "kvarn.yml", validConfig())
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.DiskSizeBytes()).To(Equal(int64(0)))
	})

	It("rejects disk size below minimum (4G)", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  disk: "2G"
setup:
  steps:
    - name: Install
      run: npm install
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("below minimum"))
	})

	It("rejects disk size with invalid suffix", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  disk: "4T"
setup:
  steps:
    - name: Install
      run: npm install
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unsupported suffix"))
	})

	It("rejects non-numeric disk size", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  disk: "bigG"
setup:
  steps:
    - name: Install
      run: npm install
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("VM cpu and memory", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("parses cpus", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  cpus: 4
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.CPUs()).To(Equal(uint(4)))
	})

	It("returns 0 when cpus is not set", func() {
		writeYAML(dir, "kvarn.yml", validConfig())
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.CPUs()).To(Equal(uint(0)))
	})

	It("parses memory in G", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  memory: "4G"
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.MemoryBytes()).To(Equal(uint64(4 * 1024 * 1024 * 1024)))
	})

	It("parses memory in M", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  memory: "4096M"
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.MemoryBytes()).To(Equal(uint64(4096 * 1024 * 1024)))
	})

	It("parses memory in GiB", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  memory: "4GiB"
setup:
  steps:
    - name: Install
      run: npm install
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.MemoryBytes()).To(Equal(uint64(4 * 1024 * 1024 * 1024)))
	})

	It("returns 0 when memory is not set", func() {
		writeYAML(dir, "kvarn.yml", validConfig())
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.MemoryBytes()).To(Equal(uint64(0)))
	})

	It("rejects memory below minimum (512M)", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  memory: "256M"
setup:
  steps:
    - name: Install
      run: npm install
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("below minimum"))
	})

	It("rejects memory with invalid suffix", func() {
		writeYAML(dir, "kvarn.yml", `
vm:
  memory: "4T"
setup:
  steps:
    - name: Install
      run: npm install
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unsupported suffix"))
	})
})

var _ = Describe("Image and Dependencies", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("parses dependencies field with multiple sources", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  nixpkgs:
    - nodejs
    - go
  nixpkgs/nixos-unstable:
    - bun
setup:
  steps:
    - name: Build
      run: go build ./...
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Dependencies).To(HaveLen(2))
		Expect(cfg.Dependencies["nixpkgs"]).To(Equal([]string{"nodejs", "go"}))
		Expect(cfg.Dependencies["nixpkgs/nixos-unstable"]).To(Equal([]string{"bun"}))
	})

	It("resolves nixpkgs to default channel", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  nixpkgs:
    - hello
setup:
  steps:
    - name: Build
      run: hello
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		resolved, err := cfg.Dependencies.Resolve()
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(HaveLen(1))
		Expect(resolved[0].FlakeURI).To(Equal("github:NixOS/nixpkgs/" + project.DefaultNixpkgsRev))
		Expect(resolved[0].Attr).To(Equal("hello"))
		Expect(resolved[0].Host).To(Equal("github.com"))
	})

	It("resolves nixpkgs/<channel> to that channel", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  nixpkgs/nixos-unstable:
    - bun
setup:
  steps:
    - name: Build
      run: bun
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		resolved, err := cfg.Dependencies.Resolve()
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(HaveLen(1))
		Expect(resolved[0].FlakeURI).To(Equal("github:NixOS/nixpkgs/nixos-unstable"))
		Expect(resolved[0].Host).To(Equal("github.com"))
	})

	It("resolves git+https flake URIs preserving the host", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  git+https://example.com/foo:
    - my_pkg
setup:
  steps:
    - name: Build
      run: my_pkg
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		resolved, err := cfg.Dependencies.Resolve()
		Expect(err).NotTo(HaveOccurred())
		Expect(resolved).To(HaveLen(1))
		Expect(resolved[0].FlakeURI).To(Equal("git+https://example.com/foo"))
		Expect(resolved[0].Host).To(Equal("example.com"))
	})

	It("rejects unknown source forms", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  "!@#$":
    - hello
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("unsupported dependency source"))
	})

	It("rejects invalid attribute names", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  nixpkgs:
    - "my pkg"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("invalid attribute"))
	})

	It("rejects attribute names that look like flag injection", func() {
		writeYAML(dir, "kvarn.yml", `
dependencies:
  nixpkgs:
    - "--evil"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("invalid attribute"))
	})

	It("returns the migration error when the legacy tools field is present", func() {
		writeYAML(dir, "kvarn.yml", `
tools:
  - go@1.22
setup:
  steps:
    - name: Build
      run: go build ./...
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("`tools:` has been replaced by `dependencies:`"))
	})

	It("returns the migration error when the removed image field is present", func() {
		writeYAML(dir, "kvarn.yml", `
image: node:20
setup:
  steps:
    - name: Build
      run: npm run build
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("`image:` is no longer supported"))
	})

	It("rejects /nix as a cache path", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - /nix/store
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("first-class feature"))
	})
})

var _ = Describe("Cache path normalization", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("resolves relative cache paths under the workspace", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - target
    - ./build/out
  entries:
    - path: node_modules
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Cache.Paths).To(Equal([]string{
			"/home/kvarn/workspace/target",
			"/home/kvarn/workspace/build/out",
		}))
		Expect(cfg.Cache.Entries).To(HaveLen(1))
		Expect(cfg.Cache.Entries[0].Path).To(Equal("/home/kvarn/workspace/node_modules"))
	})

	It("expands ~ to the kvarn home", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - "~/.cache/custom"
    - "$HOME/.cache/literal"
  entries:
    - path: "~/.local/state"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		// $HOME is not expanded: the path is relative, so it resolves
		// under the workspace like any other relative path.
		Expect(cfg.Cache.Paths).To(Equal([]string{
			"/home/kvarn/.cache/custom",
			"/home/kvarn/workspace/$HOME/.cache/literal",
		}))
		Expect(cfg.Cache.Entries[0].Path).To(Equal("/home/kvarn/.local/state"))
	})

	It("cleans absolute cache paths inside the home directory", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - /home/kvarn/.cache//app/
    - /home/kvarn/workspace/vendor/../build
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Cache.Paths).To(Equal([]string{
			"/home/kvarn/.cache/app",
			"/home/kvarn/workspace/build",
		}))
	})

	DescribeTable("drops a cache path outside the home directory with a warning",
		func(entry, wantWarning string) {
			for _, body := range []string{
				"cache:\n  paths:\n    - " + entry + "\n    - ~/.cache/kept\n",
				"cache:\n  entries:\n    - path: " + entry + "\n    - path: ~/.cache/kept\n",
			} {
				writeYAML(dir, "kvarn.yml", body)
				cfg, err := project.Load(dir)
				Expect(err).NotTo(HaveOccurred(), body)
				// A cache only makes a job faster, so the job still runs,
				// without that cache.
				var kept []string
				kept = append(kept, cfg.Cache.Paths...)
				for _, e := range cfg.Cache.Entries {
					kept = append(kept, e.Path)
				}
				Expect(kept).To(Equal([]string{"/home/kvarn/.cache/kept"}), body)
				Expect(cfg.Warnings).To(HaveLen(1), body)
				Expect(cfg.Warnings[0]).To(MatchRegexp(`^cache\.(paths|entries) entry`))
				Expect(cfg.Warnings[0]).To(ContainSubstring(wantWarning))
				Expect(cfg.Warnings[0]).To(ContainSubstring("not cached"))
			}
		},
		Entry("a system directory", "/etc", "must be inside /home/kvarn"),
		Entry("a systemd drop-in directory", "/etc/systemd/system/x.service.d", "must be inside /home/kvarn"),
		Entry("the root directory", "/", "must be inside /home/kvarn"),
		Entry("the home directory of root", "/root/.cache", "must be inside /home/kvarn"),
		Entry("a system cache", "/var/cache/app", "must be inside /home/kvarn"),
		Entry("an absolute path that climbs out with ..", "/home/kvarn/../../etc", "must be inside /home/kvarn"),
		Entry("a ~ path that climbs out with ..", `"~/../.."`, "must be inside /home/kvarn"),
		Entry("a ~ path to another home", `"~/../other"`, "must be inside /home/kvarn"),
		Entry("the home directory as ~", `"~"`, "is the home directory itself"),
		Entry("the home directory as ~/", `"~/"`, "is the home directory itself"),
		Entry("the home directory as an absolute path", "/home/kvarn/", "is the home directory itself"),
	)

	It("has no warnings for cache paths inside the home directory", func() {
		writeYAML(dir, "kvarn.yml", "cache:\n  paths:\n    - ~/.cache/app\n")
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Warnings).To(BeEmpty())
	})

	It("still refuses a cache path that cannot be read as a path", func() {
		for _, body := range []string{
			"cache:\n  paths:\n    - ../../..\n",
			"cache:\n  entries:\n    - path: /nix/store\n",
		} {
			writeYAML(dir, "kvarn.yml", body)
			_, err := project.Load(dir)
			Expect(err).To(HaveOccurred(), body)
		}
	})

	It("rejects relative paths that escape the workspace", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - ../escape
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("escapes the workspace"))
	})

	It("rejects the workspace root itself", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - /home/kvarn/workspace
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("workspace root"))
	})

	It("rejects empty cache paths", func() {
		writeYAML(dir, "kvarn.yml", `
cache:
  paths:
    - ""
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty"))
	})
})

var _ = Describe("Network config", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("accepts valid hostnames", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "proxy.golang.org"
    - "ghcr.io"
    - "my-registry.example.com"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Network.AllowedHosts).To(Equal([]project.AllowedHost{
			{Host: "proxy.golang.org"},
			{Host: "ghcr.io"},
			{Host: "my-registry.example.com"},
		}))
	})

	It("accepts valid IP addresses", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "192.168.1.1"
    - "10.0.0.1"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Network.AllowedHosts).To(HaveLen(2))
	})

	It("accepts IPv6 addresses", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "::1"
    - "2001:db8::1"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Network.AllowedHosts).To(HaveLen(2))
	})

	It("rejects entries with schemes", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "https://proxy.golang.org"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("scheme"))
	})

	It("rejects entries with paths", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "proxy.golang.org/cached"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("path"))
	})

	It("rejects entries with ports", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "proxy.golang.org:443"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("port"))
	})

	It("rejects empty entries", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - ""
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty"))
	})

	It("rejects invalid hostnames", func() {
		writeYAML(dir, "kvarn.yml", `
network:
  allowed_hosts:
    - "not a hostname!"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("not a valid hostname"))
	})

	Describe("hosts", func() {
		It("accepts hostnames mapped to IP addresses", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    dev-shop.sws.local: 127.0.0.1
    dev-admin.sws.local: "::1"
setup:
  steps:
    - name: Build
      run: echo ok
`)
			cfg, err := project.Load(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Network.HostAliases).To(Equal(map[string]string{
				"dev-shop.sws.local":  "127.0.0.1",
				"dev-admin.sws.local": "::1",
			}))
		})

		It("accepts a wildcard name", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    "*.sws.local": 127.0.0.1
setup:
  steps:
    - name: Build
      run: echo ok
`)
			cfg, err := project.Load(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Network.HostAliases).To(HaveKeyWithValue("*.sws.local", "127.0.0.1"))
		})

		It("rejects a star outside the leading label", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    "dev-*.sws.local": 127.0.0.1
setup:
  steps:
    - name: Build
      run: echo ok
`)
			_, err := project.Load(dir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("leading"))
		})

		It("keeps only the exact entries for the guest hosts file", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    "*.sws.local": 127.0.0.1
    dev-shop.sws.local: 127.0.0.9
setup:
  steps:
    - name: Build
      run: echo ok
`)
			cfg, err := project.Load(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Network.ExactHostAliases()).To(Equal(map[string]string{
				"dev-shop.sws.local": "127.0.0.9",
			}))
		})

		It("has no exact entries when every mapping is a wildcard", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    "*.sws.local": 127.0.0.1
setup:
  steps:
    - name: Build
      run: echo ok
`)
			cfg, err := project.Load(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Network.ExactHostAliases()).To(BeEmpty())
		})

		It("rejects a hostname as the value", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    dev-shop.sws.local: localhost
setup:
  steps:
    - name: Build
      run: echo ok
`)
			_, err := project.Load(dir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must map to an IP address"))
		})

		It("rejects an empty address", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    dev-shop.sws.local: ""
setup:
  steps:
    - name: Build
      run: echo ok
`)
			_, err := project.Load(dir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("empty address"))
		})

		It("rejects a name with a port", func() {
			writeYAML(dir, "kvarn.yml", `
network:
  host_aliases:
    "dev-shop.sws.local:8080": 127.0.0.1
setup:
  steps:
    - name: Build
      run: echo ok
`)
			_, err := project.Load(dir)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("port"))
		})
	})
})

var _ = Describe("Environment config", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("accepts valid env entries", func() {
		writeYAML(dir, "kvarn.yml", `
environment:
  FOO: bar
  GOPATH: /home/kvarn/custom-gopath
  _UNDERSCORE: ok
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Environment).To(HaveKeyWithValue("FOO", "bar"))
		Expect(cfg.Environment).To(HaveKeyWithValue("GOPATH", "/home/kvarn/custom-gopath"))
		Expect(cfg.Environment).To(HaveKeyWithValue("_UNDERSCORE", "ok"))
	})

	It("accepts empty values", func() {
		writeYAML(dir, "kvarn.yml", `
environment:
  FOO: ""
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Environment).To(HaveKeyWithValue("FOO", ""))
	})

	It("rejects empty key", func() {
		writeYAML(dir, "kvarn.yml", `
environment:
  "": bar
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty key"))
	})

	It("rejects keys that don't match POSIX env-var name rules", func() {
		writeYAML(dir, "kvarn.yml", `
environment:
  "1FOO": bar
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("POSIX env-var name"))
	})

	It("rejects keys with hyphens", func() {
		writeYAML(dir, "kvarn.yml", `
environment:
  "FOO-BAR": baz
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("POSIX env-var name"))
	})

	It("rejects values containing newlines", func() {
		writeYAML(dir, "kvarn.yml", "environment:\n  FOO: \"line1\\nline2\"\nsetup:\n  steps:\n    - name: Build\n      run: echo ok\n")
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("NUL or newline"))
	})

	It("rejects values containing NUL", func() {
		writeYAML(dir, "kvarn.yml", "environment:\n  FOO: \"a\\x00b\"\nsetup:\n  steps:\n    - name: Build\n      run: echo ok\n")
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("NUL or newline"))
	})
})

var _ = Describe("Secrets config", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	It("accepts valid secret names", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - HMAC_SIGN
  - DOCKERHUB_TOKEN
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		names := make([]string, len(cfg.Secrets))
		for i, s := range cfg.Secrets {
			names[i] = s.Name
		}
		Expect(names).To(ConsistOf("HMAC_SIGN", "DOCKERHUB_TOKEN"))
	})

	It("parses a mapping entry with scheme and hosts", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - PLAIN
  - name: DOCKERHUB
    scheme: basic
    hosts:
      - registry-1.docker.io
      - "*.docker.io"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		cfg, err := project.Load(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Secrets).To(HaveLen(2))
		Expect(cfg.Secrets[0]).To(Equal(project.SecretRef{Name: "PLAIN"}))
		Expect(cfg.Secrets[1].Name).To(Equal("DOCKERHUB"))
		Expect(cfg.Secrets[1].Scheme).To(Equal("basic"))
		Expect(cfg.Secrets[1].Hosts).To(ConsistOf("registry-1.docker.io", "*.docker.io"))
	})

	It("rejects an invalid scheme", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - name: TOKEN
    scheme: sigv4
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("invalid scheme"))
	})

	It("rejects a host scope with a scheme prefix", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - name: TOKEN
    scheme: bearer
    hosts:
      - "https://example.com"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must not contain a scheme"))
	})

	It("rejects empty secret name", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - ""
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty entry"))
	})

	It("rejects secret names that don't match POSIX env-var rules", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - "1FOO"
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("POSIX env-var name"))
	})

	It("rejects duplicated secret names", func() {
		writeYAML(dir, "kvarn.yml", `
secrets:
  - FOO
  - FOO
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("duplicated"))
	})

	It("rejects secret names overlapping with environment keys", func() {
		writeYAML(dir, "kvarn.yml", `
environment:
  FOO: bar
secrets:
  - FOO
setup:
  steps:
    - name: Build
      run: echo ok
`)
		_, err := project.Load(dir)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("overlaps with environment"))
	})
})

var _ = Describe("Modes config", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "projectconfig-test-*")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		os.RemoveAll(dir)
	})

	// loadModes writes a `modes:` block and returns whatever Load made of it.
	loadModes := func(body string) error {
		writeYAML(dir, "kvarn.yml", "modes:\n"+body)
		_, err := project.Load(dir)
		return err
	}

	It("accepts a definition that names every axis", func() {
		Expect(loadModes(`
  audit:
    description: Security audit against the house checklist.
    extends: review
    prompt: Check the egress allowlist.
    workspace: read-only
    validation: skip
    deliver:
      - pr-comment
    start: pull-request
    context:
      - pr-metadata
      - pr-diff
`)).To(Succeed())
	})

	It("accepts a definition that names nothing", func() {
		Expect(loadModes("  bare: {}\n")).To(Succeed())
	})

	DescribeTable("rejects a value outside an axis's vocabulary",
		func(body, wantErr string) {
			err := loadModes(body)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(wantErr))
		},
		Entry("workspace", "  m:\n    workspace: read-mostly\n", "invalid workspace"),
		Entry("validation", "  m:\n    validation: maybe\n", "invalid validation"),
		Entry("start", "  m:\n    start: tag\n", "invalid start"),
		Entry("deliver", "  m:\n    deliver:\n      - email\n", "invalid deliver"),
		Entry("context", "  m:\n    context:\n      - weather\n", "invalid context"),
	)

	It("rejects a name that shadows a built-in", func() {
		err := loadModes("  review:\n    description: mine\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`mode "review" is built in`))
	})

	It("rejects a name that is not a lowercase slug", func() {
		err := loadModes("  Review_PR:\n    extends: review\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("lowercase alphanumerics"))
	})

	It("rejects extending a mode nothing defines", func() {
		err := loadModes("  m:\n    extends: nonesuch\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`extends unknown mode "nonesuch"`))
	})

	It("accepts extending another mode in the same file, in either order", func() {
		Expect(loadModes(`
  b:
    extends: a
  a:
    extends: review
`)).To(Succeed())
	})

	It("rejects a cycle of extends", func() {
		err := loadModes(`
  a:
    extends: b
  b:
    extends: a
`)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cycle"))
	})

	It("rejects a mode that extends itself", func() {
		err := loadModes("  a:\n    extends: a\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cycle"))
	})

	It("rejects an empty deliver list, which reads as none but would inherit", func() {
		err := loadModes("  m:\n    extends: review\n    deliver: []\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("deliver: [none]"))
	})

	It("rejects an empty context list", func() {
		err := loadModes("  m:\n    extends: feedback\n    context: []\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("context: [none]"))
	})

	It("accepts context: none as the way to assemble no context", func() {
		Expect(loadModes("  m:\n    extends: feedback\n    context:\n      - none\n")).To(Succeed())
	})

	It("rejects context: none combined with another block", func() {
		err := loadModes("  m:\n    context:\n      - none\n      - pr-diff\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("combines context none"))
	})

	It("rejects deliver: none combined with another sink", func() {
		err := loadModes("  m:\n    deliver:\n      - none\n      - pr-comment\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("combines deliver none"))
	})

	It("rejects the two commit sinks together", func() {
		err := loadModes("  m:\n    deliver:\n      - follow-up-commit\n      - new-pull-request\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("land in one place or the other"))
	})

	It("rejects a duplicated sink", func() {
		err := loadModes("  m:\n    deliver:\n      - pr-comment\n      - pr-comment\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(`lists deliver "pr-comment" twice`))
	})

	It("rejects a read-only mode that delivers a commit", func() {
		err := loadModes("  m:\n    workspace: read-only\n    deliver:\n      - new-pull-request\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no changes to deliver as a commit"))
	})

	It("rejects a branch-only mode that delivers a follow-up commit", func() {
		err := loadModes("  m:\n    start: branch\n    deliver:\n      - follow-up-commit\n")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("no pull request to commit onto"))
	})
})

// The kvarn.yml validator carries its own copy of the built-in mode names,
// because the package that owns them sits downstream of this one. This is the
// guard that keeps the copy honest.
var _ = Describe("BuiltinModeNames", func() {
	It("matches the modes the coding package ships", func() {
		Expect(project.BuiltinModeNames()).To(ConsistOf(coding.Builtins().Names()))
	})
})

func writeYAML(dir, name, content string) {
	err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)
	Expect(err).NotTo(HaveOccurred())
}

func validConfig() string {
	return `
setup:
  steps:
    - name: Install
      run: npm install
`
}
