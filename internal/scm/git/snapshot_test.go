package git_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

var _ = Describe("Snapshot commits", func() {
	var (
		ctx  context.Context
		repo string
		base string
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-b", "main")
		Expect(os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)).To(Succeed())
		runGit(repo, "add", "-A")
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "commit", "-m", "base")
		base = runGit(repo, "rev-parse", "HEAD")
	})

	snapshot := func(msg string) (string, bool) {
		GinkgoHelper()
		sha, created, err := scmgit.SnapshotCommit(ctx, scmgit.SnapshotCommitOpts{
			RepoDir: repo, Message: msg, AuthorName: "kvarn", AuthorEmail: "kvarn@example.com",
		})
		Expect(err).NotTo(HaveOccurred())
		return sha, created
	}

	It("records the worktree on top of HEAD", func() {
		Expect(os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
		sha, created := snapshot("turn 1")
		Expect(created).To(BeTrue())
		Expect(runGit(repo, "rev-parse", "HEAD")).To(Equal(sha))
		Expect(runGit(repo, "rev-parse", sha+"^")).To(Equal(base))
		Expect(runGit(repo, "show", sha+":b.txt")).To(Equal("b"))
	})

	It("records nothing when the worktree matches HEAD", func() {
		sha, created := snapshot("turn 1")
		Expect(created).To(BeFalse())
		Expect(sha).To(Equal(base))
	})

	It("resets the worktree so a reverted file goes back", func() {
		Expect(os.WriteFile(filepath.Join(repo, "a.txt"), []byte("changed\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0o644)).To(Succeed())
		first, _ := snapshot("turn 1")

		Expect(scmgit.ResetWorktree(ctx, repo, base)).To(Succeed())
		Expect(os.ReadFile(filepath.Join(repo, "a.txt"))).To(Equal([]byte("a\n")))
		Expect(filepath.Join(repo, "new.txt")).NotTo(BeAnExistingFile())
		Expect(runGit(repo, "rev-parse", "HEAD")).To(Equal(first))

		second, created := snapshot("turn 2")
		Expect(created).To(BeTrue())
		diff, paths, err := scmgit.DiffCommits(ctx, repo, base, second)
		Expect(err).NotTo(HaveOccurred())
		Expect(paths).To(BeEmpty())
		Expect(diff).To(BeEmpty())
	})

	It("copies a repository and fetches a branch back from the copy", func() {
		Expect(os.WriteFile(filepath.Join(repo, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
		tip, _ := snapshot("turn 1")

		dest := filepath.Join(GinkgoT().TempDir(), "copy")
		Expect(scmgit.CopyRepo(ctx, repo, dest)).To(Succeed())
		Expect(scmgit.ResetWorktree(ctx, dest, tip)).To(Succeed())
		Expect(scmgit.DetachHead(ctx, dest, base)).To(Succeed())
		Expect(os.ReadFile(filepath.Join(dest, "b.txt"))).To(Equal([]byte("b\n")))
		Expect(runGit(dest, "rev-parse", "HEAD")).To(Equal(base))
		Expect(runGit(dest, "remote")).To(BeEmpty())

		runGit(dest, "branch", "delivered", tip)
		Expect(scmgit.FetchRef(ctx, repo, dest, "refs/heads/delivered", "refs/kvarn/submitted")).To(Succeed())
		Expect(runGit(repo, "rev-parse", "refs/kvarn/submitted")).To(Equal(tip))

		diff, paths, err := scmgit.DiffCommits(ctx, repo, base, tip)
		Expect(err).NotTo(HaveOccurred())
		Expect(paths).To(ConsistOf("b.txt"))
		Expect(diff).To(ContainSubstring("+b"))
	})

	It("copies a shallow repository with commits that no branch reaches", func() {
		// Two commits, so a depth-1 clone has a shallow boundary.
		Expect(os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a2\n"), 0o644)).To(Succeed())
		snapshot("second")
		shallow := filepath.Join(GinkgoT().TempDir(), "shallow")
		runGit(repo, "clone", "--quiet", "--no-local", "--depth", "1", "--single-branch", "file://"+repo, shallow)
		shallowBase := runGit(shallow, "rev-parse", "HEAD")

		// A commit off the branch that only a kvarn ref names, as the last
		// submitted squash is, and a checkpoint on the branch.
		Expect(os.WriteFile(filepath.Join(shallow, "s.txt"), []byte("s\n"), 0o644)).To(Succeed())
		runGit(shallow, "add", "-A")
		tree := runGit(shallow, "write-tree")
		squash := runGit(shallow, "-c", "user.name=T", "-c", "user.email=t@t", "commit-tree", tree, "-p", shallowBase, "-m", "squash")
		runGit(shallow, "update-ref", "refs/kvarn/submitted", squash)
		Expect(os.WriteFile(filepath.Join(shallow, "c.txt"), []byte("c\n"), 0o644)).To(Succeed())
		checkpoint, _, err := scmgit.SnapshotCommit(ctx, scmgit.SnapshotCommitOpts{
			RepoDir: shallow, Message: "checkpoint", AuthorName: "kvarn", AuthorEmail: "kvarn@example.com",
		})
		Expect(err).NotTo(HaveOccurred())

		dest := filepath.Join(GinkgoT().TempDir(), "copy")
		Expect(scmgit.CopyRepo(ctx, shallow, dest)).To(Succeed())
		Expect(scmgit.ResetWorktree(ctx, dest, checkpoint)).To(Succeed())
		Expect(scmgit.DetachHead(ctx, dest, squash)).To(Succeed())
		Expect(runGit(dest, "rev-parse", "HEAD")).To(Equal(squash))
		Expect(runGit(dest, "remote")).To(BeEmpty())

		// The copy must not depend on its source.
		Expect(os.RemoveAll(shallow)).To(Succeed())
		Expect(runGit(dest, "cat-file", "-t", squash)).To(Equal("commit"))
		Expect(runGit(dest, "cat-file", "-t", checkpoint)).To(Equal("commit"))
	})

	It("cuts a diff at a limit and still lists every path", func() {
		Expect(os.WriteFile(filepath.Join(repo, "big.txt"), []byte(strings.Repeat("line of text\n", 20000)), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(repo, "z.txt"), []byte("z\n"), 0o644)).To(Succeed())
		tip, _ := snapshot("turn 1")

		diff, truncated, paths, err := scmgit.DiffCommitsLimited(ctx, repo, base, tip, 1000)
		Expect(err).NotTo(HaveOccurred())
		Expect(truncated).To(BeTrue())
		Expect(len(diff)).To(Equal(1000))
		Expect(paths).To(ConsistOf("big.txt", "z.txt"))

		full, truncated, _, err := scmgit.DiffCommitsLimited(ctx, repo, base, tip, 1<<20)
		Expect(err).NotTo(HaveOccurred())
		Expect(truncated).To(BeFalse())
		Expect(full).To(HavePrefix(diff))
	})
})
