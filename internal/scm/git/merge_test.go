package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

// runGit runs a git command in dir and fails the spec if it does not succeed.
func runGit(dir string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

var _ = Describe("Completing a shallow history", func() {
	var (
		ctx     context.Context
		tmpDir  string
		bareDir string
	)

	BeforeEach(func() {
		ctx = context.Background()
		tmpDir = GinkgoT().TempDir()

		bareDir = filepath.Join(tmpDir, "bare.git")
		runGit(tmpDir, "init", "--bare", "-b", "main", bareDir)

		seed := filepath.Join(tmpDir, "seed")
		runGit(tmpDir, "clone", bareDir, seed)
		runGit(seed, "config", "user.email", "test@test.com")
		runGit(seed, "config", "user.name", "Test")

		// Deep enough that a depth-1 clone cannot see where the branches parted.
		for i := 0; i < 4; i++ {
			Expect(os.WriteFile(filepath.Join(seed, "shared.txt"), []byte(strings.Repeat("x", i+1)), 0o644)).To(Succeed())
			runGit(seed, "add", "-A")
			runGit(seed, "commit", "-m", "base work")
		}
		runGit(seed, "push", "origin", "main")

		runGit(seed, "checkout", "-b", "feature", "HEAD~2")
		Expect(os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("feature\n"), 0o644)).To(Succeed())
		runGit(seed, "add", "-A")
		runGit(seed, "commit", "-m", "feature work")
		runGit(seed, "push", "origin", "feature")
	})

	It("finds the merge base once a shallow clone is completed", func() {
		cloneDir := filepath.Join(tmpDir, "shallow")
		runGit(tmpDir, "clone", "--no-local", "--depth", "1", "--branch", "feature", "file://"+bareDir, cloneDir)

		runGit(cloneDir, "fetch", "-q", "--depth", "1", "file://"+bareDir, "+refs/heads/main:refs/heads/main")

		Expect(scmgit.IsShallow(ctx, cloneDir)).To(BeTrue())
		Expect(scmgit.HasMergeBase(ctx, cloneDir, "HEAD", "refs/heads/main")).To(BeFalse())

		Expect(scmgit.Unshallow(ctx, scmgit.UnshallowOpts{
			RepoDir: cloneDir,
			Source:  bareDir,
			Refs:    []string{"refs/heads/feature", "refs/heads/main"},
		})).To(Succeed())

		Expect(scmgit.IsShallow(ctx, cloneDir)).To(BeFalse())
		Expect(scmgit.HasMergeBase(ctx, cloneDir, "HEAD", "refs/heads/main")).To(BeTrue())
	})

	It("leaves a complete repository alone", func() {
		cloneDir := filepath.Join(tmpDir, "full")
		runGit(tmpDir, "clone", "--branch", "feature", bareDir, cloneDir)

		Expect(scmgit.Unshallow(ctx, scmgit.UnshallowOpts{
			RepoDir: cloneDir,
			Source:  bareDir,
			Refs:    []string{"refs/heads/feature"},
		})).To(Succeed())
	})
})

var _ = Describe("OnlyMerges", func() {
	var (
		ctx  context.Context
		repo string
		base string
	)

	commit := func(file, body string) string {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644)).To(Succeed())
		runGit(repo, "add", file)
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", file)
		return runGit(repo, "rev-parse", "HEAD")
	}

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		base = commit("a.txt", "a\n")
		runGit(repo, "checkout", "-q", "-b", "other")
		commit("b.txt", "b\n")
		runGit(repo, "checkout", "-q", "main")
	})

	It("is true when the only new commit is a merge", func() {
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "merge", "other")
		Expect(scmgit.OnlyMerges(ctx, repo, base, "HEAD")).To(BeTrue())
	})

	It("is false when a new commit is not a merge", func() {
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "merge", "other")
		commit("c.txt", "c\n")
		Expect(scmgit.OnlyMerges(ctx, repo, base, "HEAD")).To(BeFalse())
	})

	It("is false when there is no new commit", func() {
		Expect(scmgit.OnlyMerges(ctx, repo, base, base)).To(BeFalse())
	})
})

var _ = Describe("ConflictMarkerFiles", func() {
	var (
		ctx  context.Context
		repo string
		base string
	)

	commitFiles := func(files map[string]string) string {
		GinkgoHelper()
		for name, body := range files {
			Expect(os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644)).To(Succeed())
		}
		runGit(repo, "add", "-A")
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "change")
		return runGit(repo, "rev-parse", "HEAD")
	}

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		base = commitFiles(map[string]string{
			"docs/git.md": "<<<<<<< HEAD\nan example\n>>>>>>> other\n",
			"a.txt":       "a\n",
		})
	})

	It("lists a changed file that holds conflict markers", func() {
		head := commitFiles(map[string]string{
			"a.txt":      "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> origin/main\n",
			":weird.txt": "fine\n",
		})
		Expect(scmgit.ConflictMarkerFiles(ctx, repo, base, head)).To(ConsistOf("a.txt"))
	})

	It("ignores a file the change did not touch", func() {
		head := commitFiles(map[string]string{"a.txt": "resolved\n"})
		Expect(scmgit.ConflictMarkerFiles(ctx, repo, base, head)).To(BeEmpty())
	})
})
