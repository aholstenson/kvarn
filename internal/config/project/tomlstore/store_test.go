package tomlstore_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/config/project/tomlstore"
	generic "github.com/aholstenson/kvarn/internal/config/tomlstore"
)

var _ = Describe("Project TomlStore", func() {
	var (
		store  *tomlstore.Store
		tmpDir string
		ctx    context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "proj-store-test-*")
		Expect(err).NotTo(HaveOccurred())
		store = tomlstore.New(filepath.Join(tmpDir, "projects.toml"))
	})

	AfterEach(func() {
		os.RemoveAll(tmpDir)
	})

	It("puts and gets a project", func() {
		err := store.Put(ctx, &project.Project{
			Name:          "my-app",
			RepoURL:       "myorg/my-app",
			DefaultBranch: "main",
			Forge:         "github-myorg",
		})
		Expect(err).NotTo(HaveOccurred())

		proj, err := store.Get(ctx, "my-app")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.Name).To(Equal("my-app"))
		Expect(proj.RepoURL).To(Equal("myorg/my-app"))
		Expect(proj.DefaultBranch).To(Equal("main"))
		Expect(proj.Forge).To(Equal("github-myorg"))
	})

	It("lists projects", func() {
		Expect(store.Put(ctx, &project.Project{Name: "a", RepoURL: "org/a"})).To(Succeed())
		Expect(store.Put(ctx, &project.Project{Name: "b", RepoURL: "org/b"})).To(Succeed())

		projs, err := store.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(projs).To(HaveLen(2))
	})

	It("deletes a project", func() {
		Expect(store.Put(ctx, &project.Project{Name: "deleteme", RepoURL: "org/deleteme"})).To(Succeed())

		err := store.Delete(ctx, "deleteme")
		Expect(err).NotTo(HaveOccurred())

		_, err = store.Get(ctx, "deleteme")
		Expect(err).To(HaveOccurred())
	})

	It("returns ErrNotFound for missing project", func() {
		_, err := store.Get(ctx, "nonexistent")
		Expect(err).To(MatchError(generic.ErrNotFound))
	})

	It("returns ErrNotFound when deleting missing project", func() {
		err := store.Delete(ctx, "nonexistent")
		Expect(err).To(MatchError(generic.ErrNotFound))
	})

	It("stores forge reference", func() {
		Expect(store.Put(ctx, &project.Project{
			Name:    "app",
			RepoURL: "org/app",
			Forge:   "my-forge",
		})).To(Succeed())

		proj, err := store.Get(ctx, "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.Forge).To(Equal("my-forge"))
	})

	It("round-trips per-project PR behavior overrides", func() {
		Expect(store.Put(ctx, &project.Project{
			Name:              "app",
			RepoURL:           "org/app",
			Forge:             "github",
			BranchPrefix:      "agent",
			Labels:            []string{"automated", "needs-review"},
			CommitAuthorName:  "Project Bot",
			CommitAuthorEmail: "bot@example.com",
		})).To(Succeed())

		proj, err := store.Get(ctx, "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.BranchPrefix).To(Equal("agent"))
		Expect(proj.Labels).To(Equal([]string{"automated", "needs-review"}))
		Expect(proj.CommitAuthorName).To(Equal("Project Bot"))
		Expect(proj.CommitAuthorEmail).To(Equal("bot@example.com"))
	})

	It("leaves PR behavior overrides empty when unset", func() {
		Expect(store.Put(ctx, &project.Project{Name: "app", RepoURL: "org/app"})).To(Succeed())

		proj, err := store.Get(ctx, "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.BranchPrefix).To(BeEmpty())
		Expect(proj.Labels).To(BeEmpty())
		Expect(proj.CommitAuthorName).To(BeEmpty())
		Expect(proj.CommitAuthorEmail).To(BeEmpty())
	})

	It("round-trips clone_depth override", func() {
		depth := 250
		Expect(store.Put(ctx, &project.Project{
			Name:       "deep",
			RepoURL:    "org/deep",
			CloneDepth: &depth,
		})).To(Succeed())

		proj, err := store.Get(ctx, "deep")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.CloneDepth).NotTo(BeNil())
		Expect(*proj.CloneDepth).To(Equal(250))

		full := 0
		Expect(store.Put(ctx, &project.Project{
			Name:       "full",
			RepoURL:    "org/full",
			CloneDepth: &full,
		})).To(Succeed())

		proj, err = store.Get(ctx, "full")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.CloneDepth).NotTo(BeNil())
		Expect(*proj.CloneDepth).To(Equal(0))
	})

	It("leaves clone_depth nil when unset", func() {
		Expect(store.Put(ctx, &project.Project{Name: "app", RepoURL: "org/app"})).To(Succeed())

		proj, err := store.Get(ctx, "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.CloneDepth).To(BeNil())
	})

	It("handles missing file gracefully", func() {
		projs, err := store.List(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(projs).To(BeEmpty())
	})

	It("updates an existing project", func() {
		Expect(store.Put(ctx, &project.Project{Name: "app", RepoURL: "org/old"})).To(Succeed())
		Expect(store.Put(ctx, &project.Project{Name: "app", RepoURL: "org/new"})).To(Succeed())

		proj, err := store.Get(ctx, "app")
		Expect(err).NotTo(HaveOccurred())
		Expect(proj.RepoURL).To(Equal("org/new"))
	})

	Describe("pull_request block", func() {
		It("reads it alongside the superseded top-level toggles", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			content := `[projects.app]
repo = "org/app"
report_worklog_on_pr = false

[projects.app.pull_request]
body_instructions = "Note user-visible flag changes."
commit_trailers = ["Kvarn-Session: {{ .SessionID }}"]
report_cost_on_pr = false
`
			Expect(os.WriteFile(path, []byte(content), 0644)).To(Succeed())

			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.PullRequest.BodyInstructions).To(Equal("Note user-visible flag changes."))
			Expect(proj.PullRequest.CommitTrailers).To(Equal([]string{"Kvarn-Session: {{ .SessionID }}"}))
			Expect(*proj.PullRequest.ReportCost).To(BeFalse())
			Expect(proj.PullRequest.ReportWorklog).To(BeNil(),
				"the block did not set it; the top-level spelling is folded in later")
			Expect(*proj.ReportWorklogOnPR).To(BeFalse())
		})

		It("round-trips through Put", func() {
			Expect(store.Put(ctx, &project.Project{
				Name: "app", RepoURL: "org/app",
				PullRequest: forgeconfig.PRContent{
					TitleInstructions: "Conventional Commits.",
					TitleMaxLength:    intPtr(60),
					CommentHeaders: forgeconfig.CommentHeaders{
						NewPullRequest: "**Issue:** {{ .Metadata.issue_id }}",
					},
				},
			})).To(Succeed())

			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.PullRequest.TitleInstructions).To(Equal("Conventional Commits."))
			Expect(*proj.PullRequest.TitleMaxLength).To(Equal(60))
			Expect(proj.PullRequest.CommentHeaders.NewPullRequest).To(Equal("**Issue:** {{ .Metadata.issue_id }}"))
		})

		It("reads and round-trips the follow-up update toggle", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(os.WriteFile(path, []byte(`[projects.app]
repo = "org/app"

[projects.app.pull_request]
update_on_follow_up = false
`), 0644)).To(Succeed())

			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.PullRequest.UpdateOnFollowUp).To(HaveValue(BeFalse()))

			Expect(store.Put(ctx, proj)).To(Succeed())
			proj, err = store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.PullRequest.UpdateOnFollowUp).To(HaveValue(BeFalse()),
				"a block that sets only this key must not be dropped as empty")
		})

		It("keeps a project that only sets a comment header", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(store.Put(ctx, &project.Project{
				Name: "app", RepoURL: "org/app",
				PullRequest: forgeconfig.PRContent{CommentHeaders: forgeconfig.CommentHeaders{
					PRComment: "**Issue:** {{ .Metadata.issue_id }}",
				}},
			})).To(Succeed())

			raw, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).To(ContainSubstring("pr_comment"),
				"a header is the only thing this block sets, so isZero must not discard it")
		})

		It("does not add an empty table for a project that sets nothing", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(store.Put(ctx, &project.Project{Name: "app", RepoURL: "org/app"})).To(Succeed())

			raw, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("pull_request"))
		})
	})
	Describe("interactive block", func() {
		It("reads the interactive budget apart from the job caps", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(os.WriteFile(path, []byte(`[projects.app]
repo = "org/app"
max_cost_usd = 5.0

[projects.app.interactive]
max_cost_usd = 50.0
max_turn_cost_usd = 10.0
max_cost_ceiling_usd = 100.0
`), 0644)).To(Succeed())

			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.MaxCostUSD).To(HaveValue(Equal(5.0)))
			Expect(proj.Interactive.MaxCostUSD).To(HaveValue(Equal(50.0)))
			Expect(proj.Interactive.MaxTurnCostUSD).To(HaveValue(Equal(10.0)))
			Expect(proj.Interactive.MaxCostCeilingUSD).To(HaveValue(Equal(100.0)))
			Expect(proj.Interactive.MaxValidationRetries).To(BeNil())
		})

		It("round-trips through Put and adds no table when unset", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(store.Put(ctx, &project.Project{Name: "plain", RepoURL: "org/plain"})).To(Succeed())
			raw, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("interactive"))

			cost := 30.0
			Expect(store.Put(ctx, &project.Project{
				Name: "app", RepoURL: "org/app",
				Interactive: project.InteractiveLimits{MaxCostUSD: &cost, MaxValidationRetries: intPtr(0)},
			})).To(Succeed())
			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.Interactive.MaxCostUSD).To(HaveValue(Equal(30.0)))
			Expect(proj.Interactive.MaxValidationRetries).To(HaveValue(Equal(0)))
		})

		It("refuses a turn cap above the session total and names the project", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(os.WriteFile(path, []byte(`[projects.app]
repo = "org/app"

[projects.app.interactive]
max_cost_usd = 5.0
max_turn_cost_usd = 6.0
`), 0644)).To(Succeed())

			_, err := store.Get(ctx, "app")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("[projects.app.interactive]"))
			Expect(err.Error()).To(ContainSubstring("max_turn_cost_usd"))
		})
	})
	Describe("guest_git block", func() {
		It("reads the trust options and leaves unset keys nil", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(os.WriteFile(path, []byte(`[projects.app]
repo = "org/app"

[projects.app.guest_git]
allow_submodule_changes = true
allow_all_branches = false
`), 0644)).To(Succeed())

			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.GuestGit.AllowSubmoduleChanges).To(HaveValue(BeTrue()))
			Expect(proj.GuestGit.AllowAllBranches).To(HaveValue(BeFalse()))
			Expect(proj.GuestGit.AllowOtherIdentities).To(BeNil())
		})

		It("round-trips through Put and adds no table when unset", func() {
			path := filepath.Join(tmpDir, "projects.toml")
			Expect(store.Put(ctx, &project.Project{Name: "plain", RepoURL: "org/plain"})).To(Succeed())
			raw, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring("guest_git"))

			yes := true
			Expect(store.Put(ctx, &project.Project{
				Name: "app", RepoURL: "org/app",
				GuestGit: project.GuestGit{AllowOtherIdentities: &yes},
			})).To(Succeed())
			raw, err = os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).To(ContainSubstring("guest_git"))

			proj, err := store.Get(ctx, "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(proj.GuestGit.AllowOtherIdentities).To(HaveValue(BeTrue()))
			Expect(proj.GuestGit.AllowSubmoduleChanges).To(BeNil())
			Expect(proj.GuestGit.AllowAllBranches).To(BeNil())
		})
	})
})

func intPtr(v int) *int { return &v }
