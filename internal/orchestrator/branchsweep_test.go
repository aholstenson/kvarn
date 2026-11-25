package orchestrator_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	forgegit "github.com/aholstenson/kvarn/internal/forge/git"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// sweepForge is a mockForge whose pull request lookup can fail.
type sweepForge struct {
	*mockForge
	findErr error
}

func (f *sweepForge) FindPullRequest(ctx context.Context, opts forge.FindPROpts) (*forge.PullRequest, error) {
	if f.findErr != nil {
		return nil, f.findErr
	}
	return f.mockForge.FindPullRequest(ctx, opts)
}

var _ = Describe("Sweeping abandoned branches", func() {
	const branch = "kvarn/greeting-abc12345"

	var (
		ctx        context.Context
		tmpDir     string
		bareDir    string
		seed       string
		pushed     string
		forgeInst  *sweepForge
		sessionMgr session.Manager
		svc        *orchestrator.Service
	)

	// push commits a file on the seed and pushes it as name.
	push := func(file, name string) string {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644)).To(Succeed())
		gitIn(seed, "add", "-A")
		gitIn(seed, "commit", "-m", "add "+file)
		gitIn(seed, "push", "origin", "HEAD:refs/heads/"+name)
		return gitIn(seed, "rev-parse", "HEAD")
	}

	onForge := func(name string) bool {
		GinkgoHelper()
		return gitIn(bareDir, "for-each-ref", "--format=%(refname)", "refs/heads/"+name) != ""
	}

	record := func(projectName, name, commit string, age time.Duration) {
		GinkgoHelper()
		Expect(sessionMgr.SaveAbandonedBranch(ctx, &session.AbandonedBranch{
			Project:     projectName,
			Branch:      name,
			SessionID:   "s1",
			Commit:      commit,
			AbandonedAt: time.Now().Add(-age),
		})).To(Succeed())
	}

	records := func() []string {
		GinkgoHelper()
		list, err := sessionMgr.ListAbandonedBranches(ctx, time.Now().Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		out := make([]string, len(list))
		for i, b := range list {
			out[i] = b.Project + ":" + b.Branch
		}
		return out
	}

	sweep := func() {
		svc.SweepAbandonedBranchesForTest(time.Now().Add(-24 * time.Hour))
	}

	BeforeEach(func() {
		ctx = context.Background()
		tmpDir = GinkgoT().TempDir()
		bareDir = filepath.Join(tmpDir, "repo.git")
		gitIn(tmpDir, "init", "--bare", "-b", "main", bareDir)
		seed = filepath.Join(tmpDir, "seed")
		gitIn(tmpDir, "clone", bareDir, seed)
		gitIn(seed, "config", "user.email", "test@test.com")
		gitIn(seed, "config", "user.name", "Test")
		push("base.txt", "main")
		pushed = push("greeting.txt", branch)

		forgeInst = &sweepForge{mockForge: &mockForge{
			scmImpl:      &gitscm.Git{},
			pullRequests: map[string]*forge.PullRequestDetails{},
		}}
		sessionMgr = session.NewManager(session.NewMemStore())
		svc = orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			JobsDir: filepath.Join(tmpDir, "jobs"),
			ProjectStore: &memProjectStore{projects: map[string]*project.Project{
				"test-project":  {Name: "test-project", RepoURL: bareDir, DefaultBranch: "main", Forge: "test-forge"},
				"plain-project": {Name: "plain-project", RepoURL: bareDir, DefaultBranch: "main", Forge: "plain"},
			}},
			CredentialStore: &memCredentialStore{creds: map[string]*credential.Credential{
				"test-cred": {Name: "test-cred", Config: map[string]string{"token": "ghp_fake"}},
			}},
			ForgeConfigStore: &memForgeConfigStore{configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {Name: "test-forge", Type: "mock", Credential: "test-cred"},
				"plain":      {Name: "plain", Type: "git"},
			}},
			ForgeTypes: map[string]forge.Forge{"mock": forgeInst, "git": forgegit.New()},
			SessionMgr: sessionMgr,
		})
		DeferCleanup(stop, svc)
	})

	It("deletes a branch that still points at the pushed commit", func() {
		record("test-project", branch, pushed, 48*time.Hour)

		sweep()

		Expect(onForge(branch)).To(BeFalse())
		Expect(onForge("main")).To(BeTrue())
		Expect(records()).To(BeEmpty())
	})

	It("leaves a branch alone until the retention has passed", func() {
		record("test-project", branch, pushed, time.Hour)

		sweep()

		Expect(onForge(branch)).To(BeTrue())
		Expect(records()).To(ConsistOf("test-project:" + branch))
	})

	It("keeps a branch that somebody pushed to and forgets it", func() {
		record("test-project", branch, pushed, 48*time.Hour)
		moved := push("more.txt", branch)

		sweep()

		Expect(gitIn(bareDir, "rev-parse", "refs/heads/"+branch)).To(Equal(moved))
		Expect(records()).To(BeEmpty())
	})

	It("counts a branch that is already gone as done", func() {
		record("test-project", branch, pushed, 48*time.Hour)
		gitIn(bareDir, "update-ref", "-d", "refs/heads/"+branch)

		sweep()

		Expect(records()).To(BeEmpty())
	})

	It("keeps a branch that an open pull request uses and forgets it", func() {
		record("test-project", branch, pushed, 48*time.Hour)
		forgeInst.opened = &forge.PullRequest{Ref: "7", URL: "https://github.com/test/repo/pull/7"}
		forgeInst.pullRequests["7"] = &forge.PullRequestDetails{Ref: "7", State: "open", HeadBranch: branch, HeadSHA: pushed}

		sweep()

		Expect(onForge(branch)).To(BeTrue())
		Expect(records()).To(BeEmpty())
	})

	It("deletes a branch whose pull request was closed", func() {
		record("test-project", branch, pushed, 48*time.Hour)
		forgeInst.opened = &forge.PullRequest{Ref: "7", URL: "https://github.com/test/repo/pull/7"}
		forgeInst.pullRequests["7"] = &forge.PullRequestDetails{Ref: "7", State: "closed", HeadBranch: branch, HeadSHA: pushed}

		sweep()

		Expect(onForge(branch)).To(BeFalse())
		Expect(records()).To(BeEmpty())
	})

	It("tries again later when the forge cannot answer", func() {
		record("test-project", branch, pushed, 48*time.Hour)
		forgeInst.findErr = &forge.APIError{Op: "find PR", StatusCode: 503, Body: "unavailable"}

		sweep()
		Expect(onForge(branch)).To(BeTrue())
		Expect(records()).To(ConsistOf("test-project:" + branch))

		forgeInst.findErr = nil
		sweep()
		Expect(onForge(branch)).To(BeFalse())
		Expect(records()).To(BeEmpty())
	})

	It("keeps the branch and forgets it when the forge refuses the lookup", func() {
		record("test-project", branch, pushed, 48*time.Hour)
		forgeInst.findErr = &forge.APIError{Op: "find PR", StatusCode: 404, Body: "not found"}

		sweep()

		Expect(onForge(branch)).To(BeTrue())
		Expect(records()).To(BeEmpty())
	})

	It("forgets the branch of a project that no longer exists", func() {
		record("removed-project", branch, pushed, 48*time.Hour)

		sweep()

		Expect(onForge(branch)).To(BeTrue())
		Expect(records()).To(BeEmpty())
	})

	It("deletes the branch on a plain git forge, which has no pull requests", func() {
		record("plain-project", branch, pushed, 48*time.Hour)

		sweep()

		Expect(onForge(branch)).To(BeFalse())
		Expect(records()).To(BeEmpty())
	})
})
