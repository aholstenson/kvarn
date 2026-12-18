package project_test

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/aholstenson/kvarn/internal/project"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// writePreviewConfig writes a kvarn.yml with the given preview block and loads
// it, returning whatever Load made of it.
func writePreviewConfig(body string) (*project.Config, error) {
	dir := GinkgoT().TempDir()
	err := os.WriteFile(filepath.Join(dir, "kvarn.yml"), []byte(body), 0o644)
	Expect(err).NotTo(HaveOccurred())
	return project.Load(dir)
}

var _ = Describe("Preview config", func() {
	Describe("RefLabel", func() {
		DescribeTable("reduces a git ref to exactly one DNS label",
			func(ref string) {
				label := project.RefLabel(ref)
				Expect(label).NotTo(BeEmpty())
				Expect(label).NotTo(ContainSubstring("."))
				Expect(label).NotTo(ContainSubstring("/"))
				Expect(len(label)).To(BeNumerically("<=", project.MaxRefLabelLen))
				Expect(label).To(Equal(strings.ToLower(label)))
				Expect(label).NotTo(HavePrefix("-"))
				Expect(label).NotTo(HaveSuffix("-"))
			},
			Entry("a plain branch", "main"),
			Entry("a slashed branch", "feat/add-preview-environments"),
			Entry("an uppercase branch", "Feature/Login"),
			Entry("a branch with punctuation", "fix/issue#123_(urgent)!"),
			Entry("a very long branch", strings.Repeat("very-long-branch-name-", 10)),
			Entry("a branch of only punctuation", "///"),
			Entry("a single character", "x"),
		)

		It("passes a plain lowercase ref through unchanged", func() {
			Expect(project.RefLabel("main")).To(Equal("main"))
			Expect(project.RefLabel("release-2")).To(Equal("release-2"))
		})

		It("is deterministic", func() {
			Expect(project.RefLabel("feat/login")).To(Equal(project.RefLabel("feat/login")))
		})

		It("keeps refs that share a readable form apart", func() {
			Expect(project.RefLabel("feat/login")).NotTo(Equal(project.RefLabel("feat-login")))
			Expect(project.RefLabel("Main")).NotTo(Equal(project.RefLabel("main")))
		})

		It("keeps a readable prefix when it shortens a long ref", func() {
			label := project.RefLabel("feat/" + strings.Repeat("a", 200))
			Expect(label).To(HavePrefix("feat-a"))
			Expect(len(label)).To(Equal(project.MaxRefLabelLen))
		})
	})

	Describe("ResolveHost", func() {
		It("defaults to {ref}.{domain}", func() {
			host, err := project.ResolveHost("", project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(host).To(Equal("main.preview.example.com"))
		})

		It("expands an explicit pattern", func() {
			host, err := project.ResolveHost("assets-{ref}.{domain}", project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(host).To(Equal("assets-main.preview.example.com"))
		})

		It("tolerates a domain written with leading or trailing dots", func() {
			host, err := project.ResolveHost("", project.HostVars{Ref: "main"}, ".preview.example.com.")
			Expect(err).NotTo(HaveOccurred())
			Expect(host).To(Equal("main.preview.example.com"))
		})

		It("refuses a hostname outside the configured domain", func() {
			_, err := project.ResolveHost("admin.example.com", project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("outside the configured preview domain")))
		})

		It("refuses a suffix match that is not on a label boundary", func() {
			_, err := project.ResolveHost("evilpreview.example.com", project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("outside the configured preview domain")))
		})

		It("refuses to resolve without a domain", func() {
			_, err := project.ResolveHost("", project.HostVars{Ref: "main"}, "")
			Expect(err).To(MatchError(ContainSubstring("no preview domain is configured")))
		})

		It("expands a pull request into the hostname", func() {
			host, err := project.ResolveHost("pr-{pr}.{domain}",
				project.HostVars{Ref: "feature/login", PR: "42"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(host).To(Equal("pr-42.preview.example.com"))
		})

		It("refuses {pr} for a preview that is not of a pull request", func() {
			// Otherwise the site would answer on `pr-.preview.example.com`,
			// which nothing would ever ask for.
			_, err := project.ResolveHost("pr-{pr}.{domain}",
				project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("not started for a pull request")))
		})

		It("refuses a pull request that cannot stand as a hostname label", func() {
			_, err := project.ResolveHost("pr-{pr}.{domain}",
				project.HostVars{Ref: "main", PR: "1/evil"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("cannot stand as a hostname label")))
		})

		It("keeps a hostile ref inside one label", func() {
			host, err := project.ResolveHost("", project.HostVars{Ref: "evil.admin"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Count(host, ".")).To(Equal(strings.Count("main.preview.example.com", ".")))
			Expect(host).To(HaveSuffix(".preview.example.com"))
		})
	})

	Describe("EnvVarName", func() {
		It("uppercases the site name and replaces hyphens", func() {
			Expect(project.EnvVarName("web")).To(Equal("KVARN_PREVIEW_URL_WEB"))
			Expect(project.EnvVarName("admin-ui")).To(Equal("KVARN_PREVIEW_URL_ADMIN_UI"))
		})
	})

	Describe("Resolve", func() {
		It("resolves every site, sorted by name", func() {
			preview := project.Preview{Sites: map[string]project.PreviewSite{
				"web":    {Port: 3000},
				"assets": {Port: 8080, Host: "assets-{ref}.{domain}"},
			}}
			sites, err := preview.Resolve(project.HostVars{Ref: "feat/login"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(sites).To(HaveLen(2))
			Expect(sites[0].Name).To(Equal("assets"))
			Expect(sites[0].Port).To(Equal(uint16(8080)))
			Expect(sites[0].Host).To(HavePrefix("assets-feat-login-"))
			Expect(sites[1].Name).To(Equal("web"))
			Expect(sites[1].Host).To(HaveSuffix(".preview.example.com"))
		})

		It("gives sites that share a port their own hostnames", func() {
			preview := project.Preview{Sites: map[string]project.PreviewSite{
				"web":    {Port: 80},
				"assets": {Port: 80, Host: "assets-{ref}.{domain}"},
			}}
			sites, err := preview.Resolve(project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(sites).To(HaveLen(2))
			Expect(sites[0].Port).To(Equal(sites[1].Port))
			Expect(sites[0].Host).To(Equal("assets-main.preview.example.com"))
			Expect(sites[1].Host).To(Equal("main.preview.example.com"))
		})

		It("reports which site's pattern was rejected", func() {
			preview := project.Preview{Sites: map[string]project.PreviewSite{
				"web": {Port: 3000, Host: "admin.other.com"},
			}}
			_, err := preview.Resolve(project.HostVars{Ref: "main"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("preview.sites.web.host")))
		})
	})

	Describe("validation at load time", func() {
		It("accepts the single-site shorthand", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web, run: npm start }
  ready:
    - { name: Web up, run: "curl -fsS http://localhost:3000/healthz" }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Enabled()).To(BeTrue())
			Expect(cfg.Preview.Sites["web"].Port).To(Equal(uint16(3000)))
			Expect(cfg.Preview.Sites["web"].Host).To(BeEmpty())
			Expect(cfg.Preview.Serve).To(HaveLen(1))
			Expect(cfg.Preview.Ready).To(HaveLen(1))
		})

		It("accepts several sites with explicit hosts", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web:    { port: 3000, host: "{ref}.{domain}" }
    assets: { port: 8080, host: "assets-{ref}.{domain}" }
  serve:
    - { name: Web, run: npm start }
    - { name: Assets, run: npm run assets }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Sites).To(HaveLen(2))
		})

		It("accepts several sites on one port, served by one step", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web:    { port: 80 }
    assets: { port: 80, host: "assets-{ref}.{domain}" }
  serve:
    - { name: Web, run: npm start }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Sites).To(HaveLen(2))
			Expect(cfg.Preview.Serve).To(HaveLen(1))
		})

		It("accepts a preview whose servers are already up after setup", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
  setup:
    - { name: Domains, run: ./bin/configure-domains }
  ready:
    - { name: Web up, run: "curl -fsS http://localhost:3000/healthz" }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Serve).To(BeEmpty())
			Expect(cfg.Preview.Setup).To(HaveLen(1))
		})

		It("accepts sites named by pull request, which is what auto-start matches", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000, host: "pr-{pr}.{domain}" }
    api: { port: 4000, host: "api-pr-{pr}.{domain}" }
  serve:
    - { name: Web, run: npm start }
`)
			Expect(err).NotTo(HaveOccurred())

			sites, err := cfg.Preview.Resolve(
				project.HostVars{Ref: "feature/login", PR: "12"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(sites).To(HaveLen(2))
			Expect(sites[0].Host).To(Equal("api-pr-12.preview.example.com"))
			Expect(sites[1].Host).To(Equal("pr-12.preview.example.com"))
		})

		It("treats a config with no preview block as having no preview", func() {
			cfg, err := writePreviewConfig("setup:\n  steps: []\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Enabled()).To(BeFalse())
		})

		DescribeTable("rejects a malformed preview block",
			func(body, wantErr string) {
				_, err := writePreviewConfig(body)
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
			},
			Entry("a host pattern escaping the domain",
				`
preview:
  sites:
    web: { port: 3000, host: "admin.example.com" }
  serve:
    - { name: Web, run: npm start }
`, "must end in {domain}"),
			Entry("a host pattern with a scheme",
				`
preview:
  sites:
    web: { port: 3000, host: "https://{ref}.{domain}" }
  serve:
    - { name: Web, run: npm start }
`, "must not contain a scheme"),
			Entry("a host pattern with a path",
				`
preview:
  sites:
    web: { port: 3000, host: "{ref}.{domain}/app" }
  serve:
    - { name: Web, run: npm start }
`, "must not contain a path"),
			Entry("an unknown placeholder",
				`
preview:
  sites:
    web: { port: 3000, host: "{branch}.{domain}" }
  serve:
    - { name: Web, run: npm start }
`, "unknown placeholder"),
			Entry("a site with no port",
				`
preview:
  sites:
    web: {}
  serve:
    - { name: Web, run: npm start }
`, "has no port"),
			Entry("two sites answering on the same host",
				`
preview:
  sites:
    web:    { port: 3000 }
    assets: { port: 8080, host: "{ref}.{domain}" }
  serve:
    - { name: Web, run: npm start }
    - { name: Assets, run: npm run assets }
`, `both answer on host "{ref}.{domain}"`),
			Entry("two serve steps with the same name",
				`
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web, run: npm start }
    - { name: Web, run: npm run assets }
`, "is declared twice"),
			Entry("a preview setup step with no run command",
				`
preview:
  sites:
    web: { port: 3000 }
  setup:
    - { name: Domains }
`, "setup step \"Domains\" has empty run command"),
			Entry("a serve step with no run command",
				`
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web }
`, "has empty run command"),
			Entry("a serve step with an absolute working_dir",
				`
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web, run: npm start, working_dir: /srv/web }
`, "absolute working_dir"),
			Entry("a site name that is not env-var safe",
				`
preview:
  sites:
    Web_Site: { port: 3000 }
  serve:
    - { name: Web, run: npm start }
`, "must be lowercase alphanumerics"),
			Entry("serve steps without sites",
				`
preview:
  serve:
    - { name: Web, run: npm start }
`, "declares setup, serve, ready, state, network or interactive but no sites"),
			Entry("a ready check with no run command",
				`
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web, run: npm start }
  ready:
    - { name: Web up }
`, "has empty run command"),
		)
	})

	Describe("state", func() {
		It("accepts a preview that keeps state without declaring hooks", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
  serve:
    - { name: Web, run: docker compose up }
  state:
    paths:
      - ~/.local/share/containers/storage/volumes/pgdata
    max_size: 2GiB
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.State.Declared()).To(BeTrue())
			Expect(cfg.Preview.State.Paths).To(ConsistOf(
				"/home/kvarn/.local/share/containers/storage/volumes/pgdata"))
			Expect(cfg.Preview.State.MaxSizeBytes()).To(Equal(int64(2 * 1024 * 1024 * 1024)))
		})

		It("accepts state paths in the home directory and the workspace", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - ~/data
      - /home/kvarn/workspace/tmp/uploads
      - db/files
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.State.Paths).To(Equal([]string{
				"/home/kvarn/data",
				"/home/kvarn/workspace/tmp/uploads",
				"/home/kvarn/workspace/db/files",
			}))
		})

		DescribeTable("refuses a state path outside the home directory",
			func(entry, wantErr string) {
				_, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - ` + entry + "\n")
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
				Expect(err.Error()).To(ContainSubstring("state.paths entry"))
			},
			Entry("a system directory", "/etc", "must be inside /home/kvarn"),
			Entry("a systemd drop-in directory", "/etc/systemd/system/x.service.d", "must be inside /home/kvarn"),
			Entry("the root directory", "/", "must be inside /home/kvarn"),
			Entry("a system data directory", "/var/lib/postgresql", "must be inside /home/kvarn"),
			Entry("an absolute path that climbs out with ..", "/home/kvarn/workspace/../../../etc", "must be inside /home/kvarn"),
			Entry("a ~ path that climbs out with ..", `"~/../.."`, "must be inside /home/kvarn"),
			Entry("the home directory", `"~"`, "is the home directory itself"),
			Entry("a relative path that climbs out with ..", "../../etc", "escapes the workspace"),
		)

		It("accepts save and restore hooks", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
  state:
    save:
      - { name: Dump database, run: "pg_dump -Fc app > $KVARN_PREVIEW_STATE_DIR/app.dump" }
    restore:
      - { name: Load database, run: "pg_restore -d app $KVARN_PREVIEW_STATE_DIR/app.dump" }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.State.Save).To(HaveLen(1))
			Expect(cfg.Preview.State.Restore).To(HaveLen(1))
			Expect(cfg.Preview.State.Paths).To(BeEmpty())
		})

		It("treats a preview with no state block as keeping nothing declared", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.State.Declared()).To(BeFalse())
			Expect(cfg.Preview.State.MaxSizeBytes()).To(BeZero())
		})

		DescribeTable("rejects a state block that cannot work",
			func(body, wantErr string) {
				_, err := writePreviewConfig(body)
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
			},
			Entry("a path inside the state directory, which is captured already",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - /home/kvarn/state/pgdata
`, "is inside /home/kvarn/state"),
			Entry("a path that is also cached",
				`
cache:
  paths:
    - ~/.cache/pg
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - ~/.cache/pg/data
`, "cannot be both cache and state"),
			Entry("the workspace root, which is a fresh clone on every boot",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - /home/kvarn/workspace
`, "resolves to the workspace root"),
			Entry("a path under /nix",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - /nix/store
`, "caching /nix is a first-class feature"),
			Entry("the same path twice",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    paths:
      - ~/data
      - /home/kvarn/data
`, "is declared twice"),
			Entry("an unparseable max_size",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    max_size: huge
`, "state.max_size"),
			Entry("a save step with no run command",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    save:
      - { name: Dump }
`, `state save step "Dump" has empty run command`),
			Entry("a restore step with an absolute working_dir",
				`
preview:
  sites:
    web: { port: 3000 }
  state:
    restore:
      - { name: Load, run: ./load.sh, working_dir: /srv }
`, "absolute working_dir"),
			Entry("state without sites",
				`
preview:
  state:
    paths:
      - ~/data
`, "declares setup, serve, ready, state, network or interactive but no sites"),
		)
	})

	Describe("chat previews", func() {
		It("defaults session_host to {site}-{session}.{domain}", func() {
			host, err := project.ResolveSessionHost("", "web", project.HostVars{Session: "ab12cd34"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(host).To(Equal("web-ab12cd34.preview.example.com"))
		})

		It("expands an explicit session_host", func() {
			host, err := project.ResolveSessionHost("build-{session}.{domain}", "web",
				project.HostVars{Session: "ab12cd34"}, "preview.example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(host).To(Equal("build-ab12cd34.preview.example.com"))
		})

		It("refuses a session label that cannot stand as a hostname label", func() {
			_, err := project.ResolveSessionHost("", "web", project.HostVars{Session: "a.b"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("cannot stand as a session label")))
			_, err = project.ResolveSessionHost("", "web", project.HostVars{}, "preview.example.com")
			Expect(err).To(HaveOccurred())
		})

		It("refuses a name outside the configured domain", func() {
			_, err := project.ResolveSessionHost("{session}.{domain}", "web",
				project.HostVars{Session: "ab12cd34"}, "")
			Expect(err).To(MatchError(ContainSubstring("no preview domain")))
		})

		It("refuses a name whose label grows past the DNS limit", func() {
			_, err := project.ResolveSessionHost("", strings.Repeat("s", 60),
				project.HostVars{Session: "ab12cd34"}, "preview.example.com")
			Expect(err).To(MatchError(ContainSubstring("exceeds 63 bytes")))
		})

		It("resolves every site of a chat, next to the ref names", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web:    { port: 80, host: "pr-{pr}.{domain}", session_host: "build-{session}.{domain}" }
    static: { port: 80, host: "static-{pr}.{domain}" }
  interactive:
    enabled: true
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Interactive.Enabled).To(BeTrue())

			sites, err := cfg.Preview.ResolveSession(project.HostVars{Session: "k3x9q0aa"}, "example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(sites).To(Equal([]project.ResolvedSite{
				{Name: "static", Port: 80, Host: "static-k3x9q0aa.example.com"},
				{Name: "web", Port: 80, Host: "build-k3x9q0aa.example.com"},
			}))
		})

		It("leaves chats off unless the repository turns them on", func() {
			cfg, err := writePreviewConfig(`
preview:
  sites:
    web: { port: 3000 }
`)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Preview.Interactive.Enabled).To(BeFalse())
		})

		DescribeTable("rejects a session_host that cannot work",
			func(body, wantErr string) {
				_, err := writePreviewConfig(body)
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
			},
			Entry("a session_host without {session}",
				`
preview:
  sites:
    web: { port: 3000, session_host: "build.{domain}" }
`, "must contain {session}"),
			Entry("a session_host with {ref}",
				`
preview:
  sites:
    web: { port: 3000, session_host: "{ref}-{session}.{domain}" }
`, "uses {ref}, which a chat cannot fill"),
			Entry("a session_host with {pr}",
				`
preview:
  sites:
    web: { port: 3000, session_host: "pr-{pr}-{session}.{domain}" }
`, "uses {pr}, which a chat cannot fill"),
			Entry("a session_host escaping the domain",
				`
preview:
  sites:
    web: { port: 3000, session_host: "{session}.example.com" }
`, "must end in {domain}"),
			Entry("a host with {session}",
				`
preview:
  sites:
    web: { port: 3000, host: "{session}.{domain}" }
`, "uses {session}, which only session_host may use"),
			Entry("two sites on the same session_host",
				`
preview:
  sites:
    web:    { port: 3000, session_host: "build-{session}.{domain}" }
    assets: { port: 8080, host: "assets-{ref}.{domain}", session_host: "build-{session}.{domain}" }
`, `both answer on session_host "build-{session}.{domain}"`),
			Entry("interactive without sites",
				`
preview:
  interactive:
    enabled: true
`, "declares setup, serve, ready, state, network or interactive but no sites"),
		)
	})
})
