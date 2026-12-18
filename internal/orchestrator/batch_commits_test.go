package orchestrator_test

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/runner"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
)

// gitAgent is a batch agent whose runs the spec writes: each call of Run
// gets the workspace and the message, which is empty for the first run.
type gitAgent struct {
	mu       sync.Mutex
	messages []string
	actx     *agent.Context
	onRun    func(dir, msg string)
}

func (a *gitAgent) Start(_ context.Context, actx *agent.Context) (agent.Conversation, error) {
	a.mu.Lock()
	a.actx = actx
	a.mu.Unlock()
	return &gitConversation{a: a, dir: actx.WorkingDir}, nil
}

func (a *gitAgent) received() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.messages...)
}

func (a *gitAgent) context() *agent.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.actx
}

type gitConversation struct {
	a   *gitAgent
	dir string
}

func (c *gitConversation) Run(_ context.Context, msg string) (string, error) {
	c.a.mu.Lock()
	c.a.messages = append(c.a.messages, msg)
	onRun := c.a.onRun
	c.a.mu.Unlock()
	if onRun != nil {
		func() {
			defer GinkgoRecover()
			onRun(c.dir, msg)
		}()
	}
	return "done", nil
}

func (c *gitConversation) Summarize(context.Context) (*agent.Result, error) {
	return &agent.Result{Title: "Do the work", Description: "The agent did the work."}, nil
}

func (c *gitConversation) Close() error { return nil }

var _ = Describe("Batch runs that commit with git", func() {
	var (
		ctx        context.Context
		tmpDir     string
		bareDir    string
		baseTip    string
		ag         *gitAgent
		forgeInst  *mockForge
		sessionMgr session.Manager
		svc        *orchestrator.Service
	)

	BeforeEach(func() {
		ctx = context.Background()
		ag = &gitAgent{}
		tmpDir = GinkgoT().TempDir()
		bareDir = filepath.Join(tmpDir, "repo.git")
		gitIn(tmpDir, "init", "--bare", "-q", "-b", "main", bareDir)
		seed := filepath.Join(tmpDir, "seed")
		gitIn(tmpDir, "clone", "-q", bareDir, seed)
		Expect(os.WriteFile(filepath.Join(seed, "hello.txt"), []byte("hello\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(seed, "kvarn.yml"), []byte("version: 1\n"), 0o644)).To(Succeed())
		gitIn(seed, "add", "-A")
		gitIn(seed, "-c", "user.name=Test", "-c", "user.email=test@test.com", "-c", "commit.gpgsign=false",
			"commit", "-q", "-m", "Add hello")
		gitIn(seed, "push", "-q", "origin", "main")
		baseTip = gitIn(seed, "rev-parse", "HEAD")

		var servers []*httptest.Server
		var serversMu sync.Mutex
		DeferCleanup(func() {
			serversMu.Lock()
			defer serversMu.Unlock()
			for _, srv := range servers {
				srv.Close()
			}
		})
		factory := func(_ context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
			wsDir, err := os.MkdirTemp(tmpDir, "ws-*")
			if err != nil {
				return nil, err
			}
			if err := shipSource(opts, wsDir); err != nil {
				return nil, err
			}
			proxy := &localRunnerProxy{handler: runner.NewUnprivilegedHandler()}
			resp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{WorkingDir: wsDir})
			if err != nil {
				return nil, err
			}
			sb := newTestSandbox(proxy, resp.SessionId, wsDir)
			// The guest reaches the run's git endpoint as it would on the
			// VM's gateway.
			if opts.GitHandler != nil {
				srv := httptest.NewServer(opts.GitHandler)
				serversMu.Lock()
				servers = append(servers, srv)
				serversMu.Unlock()
				sb.gitURL = srv.URL + "/repo.git"
			}
			return sb, nil
		}

		forgeInst = &mockForge{scmImpl: &gitscm.Git{}, pullRequests: map[string]*forge.PullRequestDetails{}}
		sessionMgr = session.NewManager(session.NewMemStore())
		svc = orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			JobsDir:    filepath.Join(tmpDir, "jobs"),
			CreateOpts: vm.CreateOpts{},
			ProjectStore: &memProjectStore{projects: map[string]*project.Project{
				"test-project": {Name: "test-project", RepoURL: bareDir, DefaultBranch: "main", Forge: "test-forge"},
			}},
			CredentialStore: &memCredentialStore{creds: map[string]*credential.Credential{
				"test-cred": {Name: "test-cred", Config: map[string]string{"token": "ghp_fake"}},
			}},
			ForgeConfigStore: &memForgeConfigStore{configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {Name: "test-forge", Type: "mock", BranchPrefix: "kvarn", Credential: "test-cred"},
			}},
			ForgeTypes:     map[string]forge.Forge{"mock": forgeInst},
			SessionMgr:     sessionMgr,
			Agent:          ag,
			SandboxFactory: factory,
		})
		DeferCleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			svc.Shutdown(c)
		})
	})

	start := func(req *v1.StartJobRequest) string {
		GinkgoHelper()
		req.Project = "test-project"
		resp, err := svc.StartJob(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		return resp.SessionId
	}
	settles := func(id string) *session.Session {
		GinkgoHelper()
		var sess *session.Session
		Eventually(func() bool {
			var err error
			sess, err = sessionMgr.Get(ctx, id)
			return err == nil && sess.State.IsTerminal()
		}, "30s", "20ms").Should(BeTrue())
		return sess
	}
	// pushed returns the branches that deliveries pushed to the forge.
	pushed := func() []string {
		return strings.Fields(gitIn(bareDir, "for-each-ref", "--format=%(refname:short)", "refs/heads/kvarn"))
	}
	deliveredBranch := func() string {
		GinkgoHelper()
		branches := pushed()
		Expect(branches).To(HaveLen(1))
		return branches[0]
	}

	It("gives the agent the base branch, no head branch and the repository's recent subjects", func() {
		sess := settles(start(&v1.StartJobRequest{Prompt: "do the work"}))
		Expect(sess.State).To(Equal(session.StateCompleted))
		gw := ag.context().GitWork
		Expect(gw).NotTo(BeNil())
		Expect(gw.BaseBranch).To(Equal("main"))
		Expect(gw.HeadBranch).To(BeEmpty())
		Expect(gw.RecentCommits).To(Equal([]string{"Add hello"}))
	})

	It("pushes the commits the agent made, with the same SHAs", func() {
		var head string
		ag.onRun = func(dir, msg string) {
			if msg != "" {
				return
			}
			agentCommit(dir, "a.txt", "a\n", "Add a")
			head = agentCommit(dir, "b.txt", "b\n", "Add b")
		}
		sess := settles(start(&v1.StartJobRequest{Prompt: "do the work"}))
		Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)

		branch := deliveredBranch()
		Expect(gitIn(bareDir, "rev-parse", branch)).To(Equal(head))
		Expect(gitIn(bareDir, "log", "--format=%s", "main.."+branch)).To(Equal("Add b\nAdd a"))
		Expect(forgeInst.prCalls).To(Equal(1))
		Expect(forgeInst.lastPROpts.Title).To(Equal("Do the work"))
		Expect(forgeInst.lastPROpts.HeadBranch).To(Equal(branch))
	})

	It("commits what the agent left uncommitted on top of its commits", func() {
		var head string
		ag.onRun = func(dir, msg string) {
			if msg != "" {
				return
			}
			head = agentCommit(dir, "a.txt", "a\n", "Add a")
			Expect(os.WriteFile(filepath.Join(dir, "left.txt"), []byte("left\n"), 0o644)).To(Succeed())
		}
		sess := settles(start(&v1.StartJobRequest{Prompt: "do the work"}))
		Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)

		branch := deliveredBranch()
		Expect(gitIn(bareDir, "rev-parse", branch+"^")).To(Equal(head))
		Expect(gitIn(bareDir, "log", "-1", "--format=%s", branch)).To(Equal("Apply remaining agent changes"))
		Expect(gitIn(bareDir, "show", branch+":left.txt")).To(Equal("left"))
	})

	It("delivers one commit with the summary when the agent made none", func() {
		ag.onRun = func(dir, msg string) {
			if msg == "" {
				Expect(os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello, world\n"), 0o644)).To(Succeed())
			}
		}
		sess := settles(start(&v1.StartJobRequest{Prompt: "do the work"}))
		Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)

		branch := deliveredBranch()
		Expect(gitIn(bareDir, "rev-parse", branch+"^")).To(Equal(baseTip))
		Expect(gitIn(bareDir, "log", "-1", "--format=%s", branch)).To(Equal("Do the work"))
		Expect(gitIn(bareDir, "show", branch+":hello.txt")).To(Equal("hello, world"))
	})

	It("gives the agent one fix for refused commits and then fails without a delivery", func() {
		ag.onRun = func(dir, msg string) {
			if msg == "" {
				commitAs(dir, "a.txt", "a\n", "Add a", "Someone Else", "someone@example.com")
			}
		}
		sess := settles(start(&v1.StartJobRequest{Prompt: "do the work"}))
		Expect(sess.State).To(Equal(session.StateFailed))
		Expect(sess.Error).To(ContainSubstring("kvarn does not accept these commits"))
		Expect(sess.Error).To(ContainSubstring("Add a"))

		msgs := ag.received()
		Expect(msgs).To(HaveLen(2), "the first run and one fix")
		Expect(msgs[1]).To(ContainSubstring("it refuses these commits"))
		Expect(msgs[1]).To(ContainSubstring("Add a"))
		Expect(pushed()).To(BeEmpty())
	})

	It("delivers the work when the fix corrects the refused commit", func() {
		ag.onRun = func(dir, msg string) {
			switch {
			case msg == "":
				commitAs(dir, "a.txt", "a\n", "Add a", "Someone Else", "someone@example.com")
			case strings.Contains(msg, "it refuses these commits"):
				gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
					"commit", "-q", "--amend", "--no-edit", "--reset-author")
			}
		}
		sess := settles(start(&v1.StartJobRequest{Prompt: "do the work"}))
		Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)
		branch := deliveredBranch()
		Expect(gitIn(bareDir, "log", "-1", "--format=%an <%ae> %s", branch)).To(Equal(agentName + " <" + agentEmail + "> Add a"))
	})

	Describe("on a pull request behind its base branch", func() {
		var featureTip, mainTip string

		BeforeEach(func() {
			// The pull request's branch and its base both change hello.txt.
			work := filepath.Join(tmpDir, "work")
			gitIn(tmpDir, "clone", "-q", bareDir, work)
			gitIn(work, "checkout", "-q", "-b", "feature")
			featureTip = commitAs(work, "hello.txt", "hello from the feature\n", "Change hello", "Test", "test@test.com")
			gitIn(work, "push", "-q", "origin", "feature")
			gitIn(work, "checkout", "-q", "main")
			mainTip = commitAs(work, "hello.txt", "hello from main\n", "Change hello on main", "Test", "test@test.com")
			gitIn(work, "push", "-q", "origin", "main")
			forgeInst.pullRequests["7"] = &forge.PullRequestDetails{
				Ref: "7", State: "open", HeadBranch: "feature", HeadSHA: featureTip, HeadRepo: "owner/repo",
				BaseBranch: "main", BaseRepo: "owner/repo", Title: "Change hello", URL: "https://example.com/pull/7",
			}
		})

		// startMerge fetches origin and merges its base branch, which
		// conflicts and leaves the merge unfinished.
		startMerge := func(dir string) {
			GinkgoHelper()
			gitIn(dir, "fetch", "-q", "origin")
			Expect(gitIn(dir, "rev-parse", "origin/main")).To(Equal(mainTip))
			mergeCmd := exec.Command("git", "-c", "user.name="+agentName, "-c", "user.email="+agentEmail,
				"merge", "-q", "--no-ff", "origin/main")
			mergeCmd.Dir = dir
			out, err := mergeCmd.CombinedOutput()
			Expect(err).To(HaveOccurred())
			Expect(string(out)).To(ContainSubstring("CONFLICT"), "the merge conflicts")
		}
		// finishMerge resolves the conflict and commits the merge.
		finishMerge := func(dir string) string {
			GinkgoHelper()
			Expect(os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from both\n"), 0o644)).To(Succeed())
			gitIn(dir, "add", "hello.txt")
			gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
				"commit", "-q", "--no-edit")
			return gitIn(dir, "rev-parse", "HEAD")
		}
		resolveConflicts := func() *session.Session {
			GinkgoHelper()
			return settles(start(&v1.StartJobRequest{
				Prompt:    "merge the base branch",
				Mode:      "resolve-conflicts",
				StartFrom: &v1.StartJobRequest_PrRef{PrRef: "7"},
			}))
		}
		expectMerge := func(merge string) {
			GinkgoHelper()
			Expect(gitIn(bareDir, "rev-parse", "feature")).To(Equal(merge))
			Expect(gitIn(bareDir, "rev-parse", "feature^1")).To(Equal(featureTip))
			Expect(gitIn(bareDir, "rev-parse", "feature^2")).To(Equal(mainTip))
			Expect(gitIn(bareDir, "show", "feature:hello.txt")).To(Equal("hello from both"))
			Expect(forgeInst.prCalls).To(Equal(0))
		}

		It("merges origin's base branch and delivers the merge commit", func() {
			var merge string
			ag.onRun = func(dir, msg string) {
				if msg == "" {
					startMerge(dir)
					merge = finishMerge(dir)
				}
			}
			sess := resolveConflicts()
			Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)

			gw := ag.context().GitWork
			Expect(gw).NotTo(BeNil())
			Expect(gw.HeadBranch).To(Equal("feature"))
			expectMerge(merge)
		})

		// resolveMerge resolves the conflict and stages the result, but does
		// not commit the merge.
		resolveMerge := func(dir string) {
			GinkgoHelper()
			Expect(os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from both\n"), 0o644)).To(Succeed())
			gitIn(dir, "add", "hello.txt")
		}
		// mergeFix is how the fix message for the unfinished merge starts.
		mergeFix := "kvarn cannot deliver your work: in your workspace a merge of origin/main ("

		It("gives the agent one fix to commit a resolved merge, then delivers the merge commit", func() {
			var merge string
			ag.onRun = func(dir, msg string) {
				switch {
				case msg == "":
					startMerge(dir)
					resolveMerge(dir)
				case strings.Contains(msg, mergeFix):
					Expect(msg).To(ContainSubstring("is not committed"))
					Expect(msg).To(ContainSubstring("`git commit --no-edit`"))
					Expect(msg).To(ContainSubstring("`git merge --abort`"))
					merge = finishMerge(dir)
				}
			}
			sess := resolveConflicts()
			Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)
			Expect(ag.received()).To(HaveLen(2))
			expectMerge(merge)
			Expect(gitIn(bareDir, "log", "--format=%s", featureTip+"..feature")).NotTo(ContainSubstring("Apply remaining agent changes"))
		})

		It("gives the agent one fix to finish a merge it left with conflict markers", func() {
			var merge string
			ag.onRun = func(dir, msg string) {
				switch {
				case msg == "":
					startMerge(dir)
				case strings.Contains(msg, mergeFix):
					merge = finishMerge(dir)
				}
			}
			sess := resolveConflicts()
			Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)
			Expect(ag.received()).To(HaveLen(2))
			expectMerge(merge)
		})

		It("delivers nothing when the merge stays unfinished", func() {
			ag.onRun = func(dir, msg string) {
				if msg == "" {
					startMerge(dir)
					resolveMerge(dir)
				}
			}
			sess := resolveConflicts()
			Expect(sess.State).To(Equal(session.StateFailed))
			Expect(sess.Error).To(MatchRegexp(`in the agent's workspace a merge of origin/main \([0-9a-f]{12}\) is not committed, so nothing was delivered`))
			Expect(ag.received()).To(HaveLen(2))
			Expect(gitIn(bareDir, "rev-parse", "feature")).To(Equal(featureTip))
		})

		It("delivers nothing when conflict markers stay after the merge state is gone", func() {
			ag.onRun = func(dir, msg string) {
				if msg == "" {
					startMerge(dir)
					// The worktree keeps the conflict markers, but git no
					// longer knows of the merge.
					gitIn(dir, "merge", "--quit")
				}
			}
			sess := resolveConflicts()
			Expect(sess.State).To(Equal(session.StateFailed))
			Expect(ag.received()).To(HaveLen(2))
			Expect(ag.received()[1]).To(ContainSubstring("they hold conflict markers: hello.txt"))
			Expect(sess.Error).To(ContainSubstring("these files hold conflict markers that are not committed, so nothing was delivered: hello.txt"))
			Expect(gitIn(bareDir, "rev-parse", "feature")).To(Equal(featureTip))
		})
	})

	It("gives a read-only run no git endpoint and delivers nothing", func() {
		sess := settles(start(&v1.StartJobRequest{Prompt: "look around", Mode: "research"}))
		Expect(sess.State).To(Equal(session.StateCompleted), sess.Error)
		Expect(ag.context().GitWork).To(BeNil())
		Expect(pushed()).To(BeEmpty())
	})
})
