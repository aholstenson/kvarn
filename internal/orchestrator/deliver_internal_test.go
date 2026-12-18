package orchestrator

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/coding"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("preparing the commits of a delivery", func() {
	var (
		ctx  context.Context
		repo string
		from string
		svc  *Service
	)

	gitq := func(args ...string) string {
		GinkgoHelper()
		return chatGitRun(repo, append([]string{"-c", "commit.gpgsign=false"}, args...)...)
	}
	write := func(file, content string) {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(repo, file), []byte(content), 0o644)).To(Succeed())
	}
	commit := func(file, content, msg string) string {
		GinkgoHelper()
		write(file, content)
		gitq("add", file)
		gitq("commit", "-q", "-m", msg)
		return gitq("rev-parse", "HEAD")
	}
	// commitAndRevert adds a commit and its revert on top of from, so the
	// work has own commits and the tree of from.
	commitAndRevert := func() string {
		GinkgoHelper()
		gitq("checkout", "-q", "--detach", from)
		commit("x.txt", "x\n", "feat: Add x")
		gitq("revert", "--no-edit", "HEAD")
		return gitq("rev-parse", "HEAD")
	}
	request := func(head string, pr *prTarget) deliveryRequest {
		GinkgoHelper()
		req := deliveryRequest{
			mode:        &coding.Mode{Name: "chat"},
			sessionID:   "s1",
			agentResult: &agent.Result{Title: "Add x", Description: "Adds x."},
			baseBranch:  "main",
			cloneDir:    repo,
			pr:          pr,
			behavior: forgeconfig.Behavior{
				BranchPrefix:      "kvarn",
				CommitAuthorName:  "kvarn",
				CommitAuthorEmail: "kvarn@example.com",
			},
			log: slog.Default(),
		}
		Expect(readyCommits{from: from, head: head, checkpoint: head}.prepare(ctx, repo, &req)).To(Succeed())
		return req
	}

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		chatGitRun(repo, "init", "-q", "-b", "main")
		chatGitRun(repo, "config", "user.name", "Test")
		chatGitRun(repo, "config", "user.email", "test@test.com")
		commit("a.txt", "a\n", "feat: Add a")
		from = commit("b.txt", "b\n", "feat: Add b")
		svc = &Service{sessionMgr: session.NewManager(session.NewMemStore())}
	})

	It("opens no pull request for commits that cancel out", func() {
		plan := &deliveryPlan{}
		Expect(svc.prepareNewPullRequest(ctx, request(commitAndRevert(), nil), plan)).To(Succeed())
		Expect(plan.Push).To(BeNil())
		Expect(plan.PullRequest).To(BeNil())
	})

	It("pushes no follow-up for commits that cancel out", func() {
		pr := &prTarget{ref: "7", headBranch: "feature", headSHA: from}
		plan := &deliveryPlan{}
		Expect(svc.prepareFollowup(ctx, request(commitAndRevert(), pr), plan, &deliveryExtras{})).To(Succeed())
		Expect(plan.Push).To(BeNil())
		Expect(plan.Comment).To(BeNil())
	})

	It("pushes a follow-up merge that brings the base branch in without a change", func() {
		// The base branch adds b.txt with the same content that the pull
		// request already has, so the merge keeps the tree of from.
		gitq("checkout", "-q", "-b", "base", from+"~1")
		commit("b.txt", "b\n", "feat: Add b on the base")
		gitq("checkout", "-q", "--detach", from)
		gitq("merge", "-q", "--no-ff", "-m", "Merge base", "base")
		merged := gitq("rev-parse", "HEAD")
		Expect(gitq("rev-parse", merged+"^{tree}")).To(Equal(gitq("rev-parse", from+"^{tree}")))

		pr := &prTarget{ref: "7", headBranch: "feature", headSHA: from}
		plan := &deliveryPlan{}
		Expect(svc.prepareFollowup(ctx, request(merged, pr), plan, &deliveryExtras{})).To(Succeed())
		Expect(plan.Push).NotTo(BeNil())
		Expect(plan.Push.Commit).To(Equal(merged))
	})

	It("says that --pr-text had no effect when the submit opens the pull request", func() {
		gitq("checkout", "-q", "--detach", from)
		head := commit("x.txt", "x\n", "feat: Add x")
		req := request(head, nil)
		req.revisePRText = true
		plan := &deliveryPlan{}
		Expect(svc.prepareNewPullRequest(ctx, req, plan)).To(Succeed())
		Expect(plan.PullRequest).NotTo(BeNil())
		Expect(plan.Revise).To(Equal(&reviseStep{ByRequest: true, Skipped: newPullRequestRevisionReason}))
	})
})
