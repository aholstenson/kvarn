package orchestrator

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/gitserve"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/scm/mirror"
)

// chatGitRun runs git in dir with a fixed identity and returns its trimmed
// output.
func chatGitRun(dir string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@test.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// hasObject reports whether the repository in dir holds the object id.
func hasObject(dir, id string) bool {
	return exec.Command("git", "-C", dir, "cat-file", "-e", id).Run() == nil
}

var _ = Describe("chat git remote", func() {
	var (
		ctx       context.Context
		tmp       string
		forgeDir  string
		work      string
		clone     string
		proj      *project.Project
		svc       *Service
		head      string
		headCalls atomic.Int32
		clock     time.Time
	)

	commitOn := func(branch, file, msg string) string {
		GinkgoHelper()
		if out, _ := exec.Command("git", "-C", work, "symbolic-ref", "--short", "HEAD").Output(); strings.TrimSpace(string(out)) != branch {
			chatGitRun(work, "checkout", "-q", branch)
		}
		Expect(os.WriteFile(filepath.Join(work, file), []byte(msg+"\n"), 0o644)).To(Succeed())
		chatGitRun(work, "add", file)
		chatGitRun(work, "commit", "-q", "-m", msg)
		chatGitRun(work, "push", "-q", "origin", branch)
		return chatGitRun(work, "rev-parse", "HEAD")
	}

	newRemote := func(spec jobSpec) *gitRemote {
		spec.proj = proj
		g := svc.newGitRemote(ctx, spec, clone, func(context.Context) (string, error) {
			headCalls.Add(1)
			return head, nil
		}, slog.Default())
		g.now = func() time.Time { return clock }
		return g
	}
	nsBranches := func() []string {
		GinkgoHelper()
		tips, err := namespaceTips(ctx, clone)
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for b := range tips {
			out = append(out, b)
		}
		return out
	}

	BeforeEach(func() {
		ctx = context.Background()
		tmp = GinkgoT().TempDir()
		forgeDir = filepath.Join(tmp, "forge.git")
		work = filepath.Join(tmp, "work")
		clone = filepath.Join(tmp, "clone")
		head = ""
		headCalls.Store(0)
		clock = time.Unix(1_700_000_000, 0)

		chatGitRun(tmp, "init", "-q", "--bare", "-b", "main", forgeDir)
		chatGitRun(tmp, "clone", "-q", forgeDir, work)
		chatGitRun(work, "symbolic-ref", "HEAD", "refs/heads/main")
		commitOn("main", "a.txt", "feat: Add a")
		commitOn("main", "b.txt", "fix: Repair b")
		chatGitRun(work, "checkout", "-q", "-b", "feature")
		commitOn("feature", "f.txt", "feat: Add f")
		chatGitRun(work, "checkout", "-q", "main")
		chatGitRun(work, "checkout", "-q", "-b", "other")
		commitOn("other", "o.txt", "secret: Other work")

		// The chat clone is shallow and has one branch, as prepareRun
		// makes it.
		chatGitRun(tmp, "clone", "-q", "--depth", "1", "--single-branch", "--branch", "main", "file://"+forgeDir, clone)

		proj = &project.Project{Name: "demo", RepoURL: forgeDir, DefaultBranch: "main"}
		svc = &Service{}
	})

	It("serves only the base branch, the head branch and the default branch", func() {
		otherTip := chatGitRun(work, "rev-parse", "other")
		head = "feature"
		g := newRemote(jobSpec{baseBranch: "main"})

		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(nsBranches()).To(ConsistOf("main", "feature"))
		Expect(hasObject(clone, otherTip)).To(BeFalse(), "a branch that is not allowed never reaches the clone")
	})

	It("serves every branch when the project allows it", func() {
		yes := true
		proj.GuestGit.AllowAllBranches = &yes
		g := newRemote(jobSpec{baseBranch: "main"})

		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(nsBranches()).To(ConsistOf("main", "feature", "other"))
	})

	It("serves every branch when the host allows it", func() {
		yes := true
		svc.guestGit.AllowAllBranches = &yes
		g := newRemote(jobSpec{baseBranch: "main"})

		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(nsBranches()).To(ConsistOf("main", "feature", "other"))
	})

	It("takes the branches out of the mirror when the host has one", func() {
		otherTip := chatGitRun(work, "rev-parse", "other")
		svc.repoMirror = mirror.New(filepath.Join(tmp, "mirrors"))
		head = "feature"
		g := newRemote(jobSpec{baseBranch: "main"})

		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(nsBranches()).To(ConsistOf("main", "feature"))
		Expect(gitscm.ResolveRef(ctx, clone, originRefPrefix+"feature")).To(Equal(chatGitRun(work, "rev-parse", "feature")))
		Expect(hasObject(clone, otherTip)).To(BeFalse())
	})

	It("follows a branch that moved and removes a branch that the forge deleted", func() {
		head = "feature"
		g := newRemote(jobSpec{baseBranch: "main"})
		Expect(g.Refresh(ctx)).To(Succeed())

		newTip := commitOn("main", "c.txt", "feat: Add c")
		chatGitRun(forgeDir, "update-ref", "-d", "refs/heads/feature")
		clock = clock.Add(gitRefreshInterval)

		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(nsBranches()).To(ConsistOf("main"))
		Expect(gitscm.ResolveRef(ctx, clone, originRefPrefix+"main")).To(Equal(newTip))
	})

	It("does not ask the forge again within the interval", func() {
		g := newRemote(jobSpec{baseBranch: "main"})
		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(headCalls.Load()).To(Equal(int32(1)))

		clock = clock.Add(gitRefreshInterval)
		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(headCalls.Load()).To(Equal(int32(2)))
	})

	It("shares one refresh between concurrent requests", func() {
		prev := gitRefreshInterval
		gitRefreshInterval = 0
		DeferCleanup(func() { gitRefreshInterval = prev })

		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		g := newRemote(jobSpec{baseBranch: "main"})
		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return "", nil
		}

		var wg sync.WaitGroup
		errs := make([]error, 5)
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[0] = g.Refresh(ctx)
		}()
		Eventually(entered).Should(Receive())
		for i := 1; i < len(errs); i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = g.Refresh(ctx)
			}(i)
		}
		// The other requests join the refresh in flight; give them time to
		// reach it before it ends.
		time.Sleep(100 * time.Millisecond)
		close(release)
		wg.Wait()

		for _, err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(headCalls.Load()).To(Equal(int32(1)))
	})

	It("tells the guest when the base branch does not exist on the forge", func() {
		g := newRemote(jobSpec{baseBranch: "gone"})

		err := g.Refresh(ctx)
		var pub *gitserve.PublicError
		Expect(errors.As(err, &pub)).To(BeTrue())
		Expect(pub.Message).To(ContainSubstring(`"gone"`))
		Expect(nsBranches()).To(ConsistOf("main"), "the other branches are still served")
	})

	It("keeps an error of the forge from the guest", func() {
		proj.RepoURL = filepath.Join(tmp, "missing.git")
		g := newRemote(jobSpec{baseBranch: "main"})

		err := g.Refresh(ctx)
		Expect(err).To(HaveOccurred())
		var pub *gitserve.PublicError
		Expect(errors.As(err, &pub)).To(BeFalse())
	})

	It("keeps a failure for the interval, so a guest cannot make it ask the forge again", func() {
		g := newRemote(jobSpec{baseBranch: "main"})
		fail := errors.New("the forge is down")
		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			return "", fail
		}
		Expect(g.Refresh(ctx)).To(MatchError(fail))
		Expect(g.Refresh(ctx)).To(MatchError(fail))
		Expect(headCalls.Load()).To(Equal(int32(1)))

		clock = clock.Add(gitRefreshInterval)
		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			return "", nil
		}
		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(headCalls.Load()).To(Equal(int32(2)))
	})

	It("does not keep a failure of the refresh before the boot", func() {
		g := newRemote(jobSpec{baseBranch: "main"})
		fail := errors.New("the forge is down")
		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			return "", fail
		}
		g.populate(ctx)
		Expect(headCalls.Load()).To(Equal(int32(1)))

		// The guest's first fetch comes within the interval and still asks
		// the forge again.
		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			return "", nil
		}
		Expect(g.Refresh(ctx)).To(Succeed())
		Expect(headCalls.Load()).To(Equal(int32(2)))
	})

	It("asks the forge again before the boot when a guest's failure is kept", func() {
		g := newRemote(jobSpec{baseBranch: "main"})
		fail := errors.New("the forge is down")
		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			return "", fail
		}
		Expect(g.Refresh(ctx)).To(MatchError(fail))

		g.headBranch = func(context.Context) (string, error) {
			headCalls.Add(1)
			return "", nil
		}
		g.populate(ctx)
		Expect(headCalls.Load()).To(Equal(int32(2)))
		Expect(g.Refresh(ctx)).To(Succeed(), "the success of the refresh before the boot is kept")
		Expect(headCalls.Load()).To(Equal(int32(2)))
	})

	It("completes the clone's history when the merge base lies deeper than its depth", func() {
		// A pull request whose branch parted from main several commits ago.
		chatGitRun(work, "checkout", "-q", "main")
		chatGitRun(work, "checkout", "-q", "-b", "pr")
		commitOn("pr", "p1.txt", "feat: Add p1")
		commitOn("pr", "p2.txt", "feat: Add p2")
		commitOn("main", "m1.txt", "feat: Add m1")
		Expect(os.RemoveAll(clone)).To(Succeed())
		chatGitRun(tmp, "clone", "-q", "--depth", "1", "--single-branch", "--branch", "pr", "file://"+forgeDir, clone)

		head = "pr"
		g := newRemote(jobSpec{baseBranch: "main", pr: &prTarget{headBranch: "pr"}})
		Expect(g.Refresh(ctx)).To(Succeed())

		ok, err := gitscm.HasMergeBase(ctx, clone, "HEAD", originRefPrefix+"main")
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
	})

	It("serves the branches to a git client, read only", func() {
		head = "feature"
		g := newRemote(jobSpec{baseBranch: "main"})
		srv := httptest.NewServer(g.Handler())
		DeferCleanup(srv.Close)

		guest := filepath.Join(tmp, "guest")
		chatGitRun(tmp, "clone", "-q", clone, guest)
		chatGitRun(guest, "remote", "set-head", "origin", "-d")
		chatGitRun(guest, "remote", "set-url", "origin", srv.URL+"/repo.git")
		chatGitRun(guest, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
		chatGitRun(guest, "fetch", "-q", "--prune", "origin")

		refs := chatGitRun(guest, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")
		Expect(strings.Fields(refs)).To(ConsistOf("refs/remotes/origin/main", "refs/remotes/origin/feature"))
		Expect(chatGitRun(guest, "rev-parse", "origin/feature")).To(Equal(chatGitRun(work, "rev-parse", "feature")))

		push := exec.Command("git", "-C", guest, "push", "origin", "HEAD:refs/heads/main")
		out, err := push.CombinedOutput()
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("pushing is not possible"))
	})
})

// fetchRunner is a guest runner whose `git fetch` fails a given number of
// times. Every other command succeeds.
type fetchRunner struct {
	sandbox.RunnerProxy

	mu       sync.Mutex
	failures int
	fetches  int
}

func (r *fetchRunner) Exec(_ context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.Command != "git" {
		return &v1.ExecResponse{}, nil
	}
	r.fetches++
	if r.fetches <= r.failures {
		return &v1.ExecResponse{ExitCode: 128, Stderr: "fatal: unable to access origin"}, nil
	}
	return &v1.ExecResponse{}, nil
}

func (r *fetchRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fetches
}

// fetchSandbox is a sandbox with only what configureGuestRemote uses.
type fetchSandbox struct {
	Sandbox
	runner *fetchRunner
}

func (s *fetchSandbox) GetRunner() sandbox.RunnerProxy { return s.runner }
func (s *fetchSandbox) GetWorkingDir() string          { return "/workspace" }
func (s *fetchSandbox) GitRemoteURL() string           { return "http://gateway/repo.git" }

var _ = Describe("the guest's first fetch", func() {
	BeforeEach(func() {
		prev := guestFetchRetryDelay
		guestFetchRetryDelay = func() time.Duration { return 10 * time.Millisecond }
		DeferCleanup(func() { guestFetchRetryDelay = prev })
	})

	It("tries a failed fetch one more time", func() {
		runner := &fetchRunner{failures: 1}
		configureGuestRemote(context.Background(), &fetchSandbox{runner: runner}, slog.Default())
		Expect(runner.count()).To(Equal(2))
	})

	It("stops after the second failure", func() {
		runner := &fetchRunner{failures: 5}
		configureGuestRemote(context.Background(), &fetchSandbox{runner: runner}, slog.Default())
		Expect(runner.count()).To(Equal(2))
	})

	It("fetches once when the fetch succeeds", func() {
		runner := &fetchRunner{}
		configureGuestRemote(context.Background(), &fetchSandbox{runner: runner}, slog.Default())
		Expect(runner.count()).To(Equal(1))
	})
})
