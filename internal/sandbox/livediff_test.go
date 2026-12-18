package sandbox_test

import (
	"context"
	"os"
	"path/filepath"

	"github.com/aholstenson/kvarn/internal/sandbox"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Live workspace reads", func() {
	var (
		ctx    context.Context
		runner *gitRunnerProxy
		ws     string
		base   string
	)

	BeforeEach(func() {
		ctx = context.Background()
		runner = newGitRunner()
		ws = filepath.Join(GinkgoT().TempDir(), "workspace")
		Expect(os.MkdirAll(ws, 0o755)).To(Succeed())
		git(ws, "init", "-b", "main")
		git(ws, "config", "user.email", "test@example.com")
		git(ws, "config", "user.name", "Test")
		writeFile(ws, ".gitignore", "*.log\n", 0o644)
		writeFile(ws, "plain.txt", "original\n", 0o644)
		writeFile(ws, "stale.txt", "remove me\n", 0o644)
		writeFile(ws, "docs/guide.md", "guide\n", 0o644)
		git(ws, "add", "-A")
		git(ws, "commit", "-m", "baseline")
		base = gitOut(ws, "rev-parse", "HEAD")
	})

	// makeChanges edits the workspace the way an agent does mid-turn: some
	// changes staged, most not, and one ignored file.
	makeChanges := func() {
		GinkgoHelper()
		writeFile(ws, "plain.txt", "updated\n", 0o644)
		writeFile(ws, "new.sh", "#!/bin/sh\n", 0o755)
		Expect(os.Remove(filepath.Join(ws, "stale.txt"))).To(Succeed())
		Expect(os.Symlink("plain.txt", filepath.Join(ws, "link"))).To(Succeed())
		writeFile(ws, "build.log", "ignored\n", 0o644)
		writeFile(ws, "staged.txt", "staged\n", 0o644)
		git(ws, "add", "staged.txt")
	}

	It("snapshots the workspace without changing the agent's index", func() {
		makeChanges()
		indexBefore, err := os.ReadFile(filepath.Join(ws, ".git", "index"))
		Expect(err).NotTo(HaveOccurred())
		statusBefore := gitOut(ws, "status", "--porcelain")

		tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		Expect(tree).To(MatchRegexp(`^[0-9a-f]{40}$`))

		indexAfter, err := os.ReadFile(filepath.Join(ws, ".git", "index"))
		Expect(err).NotTo(HaveOccurred())
		Expect(indexAfter).To(Equal(indexBefore), "the real index is unchanged")
		Expect(gitOut(ws, "status", "--porcelain")).To(Equal(statusBefore))
		Expect(gitOut(ws, "diff", "--cached", "--name-only")).To(Equal("staged.txt"))
		Expect(filepath.Join(ws, ".git", "index.lock")).NotTo(BeAnExistingFile())

		By("recording the same tree that staging everything would")
		git(ws, "add", "-A")
		Expect(gitOut(ws, "write-tree")).To(Equal(tree))
	})

	It("gives the same tree for the same content", func() {
		makeChanges()
		first, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		second, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		Expect(second).To(Equal(first))

		writeFile(ws, "plain.txt", "changed again\n", 0o644)
		third, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		Expect(third).NotTo(Equal(first))
	})

	It("snapshots files that the index marks as unchanged or skipped", func() {
		git(ws, "update-index", "--assume-unchanged", "plain.txt")
		git(ws, "update-index", "--skip-worktree", "docs/guide.md")
		writeFile(ws, "plain.txt", "updated\n", 0o644)
		writeFile(ws, "docs/guide.md", "changed\n", 0o644)
		Expect(gitOut(ws, "status", "--porcelain")).To(BeEmpty(), "git status hides the changes")

		tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		Expect(gitOut(ws, "show", tree+":plain.txt")).To(Equal("updated"))
		Expect(gitOut(ws, "show", tree+":docs/guide.md")).To(Equal("changed"))
		Expect(gitOut(ws, "ls-files", "-v", "plain.txt", "docs/guide.md")).To(Equal("S docs/guide.md\nh plain.txt"))

		diff, err := sandbox.DiffWorkspace(ctx, runner, ws, base, tree, 1<<20)
		Expect(err).NotTo(HaveOccurred())
		Expect(diff.Paths).To(ConsistOf("docs/guide.md", "plain.txt"))
	})

	It("snapshots a workspace that has no index yet", func() {
		Expect(os.Remove(filepath.Join(ws, ".git", "index"))).To(Succeed())
		tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		Expect(tree).To(Equal(gitOut(ws, "rev-parse", "HEAD^{tree}")))
		Expect(filepath.Join(ws, ".git", "index")).NotTo(BeAnExistingFile())
	})

	It("diffs the snapshot against the base and leaves ignored files out", func() {
		makeChanges()
		tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())

		d, err := sandbox.DiffWorkspace(ctx, runner, ws, base, tree, 1<<20)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Truncated).To(BeFalse())
		Expect(d.Paths).To(ConsistOf("plain.txt", "new.sh", "stale.txt", "link", "staged.txt"))
		Expect(d.Diff).To(ContainSubstring("+updated"))
		Expect(d.Diff).To(ContainSubstring("new file mode 100755"))
		Expect(d.Diff).NotTo(ContainSubstring("build.log"))
	})

	It("cuts a long diff and keeps the path list complete", func() {
		makeChanges()
		tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())

		d, err := sandbox.DiffWorkspace(ctx, runner, ws, base, tree, 40)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Truncated).To(BeTrue())
		Expect(d.Diff).To(HaveLen(40))
		Expect(d.Paths).To(HaveLen(5))
	})

	It("returns an empty diff when nothing changed", func() {
		tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
		Expect(err).NotTo(HaveOccurred())
		d, err := sandbox.DiffWorkspace(ctx, runner, ws, base, tree, 1<<20)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Diff).To(BeEmpty())
		Expect(d.Paths).To(BeEmpty())
	})

	It("refuses revisions that are not object ids", func() {
		_, err := sandbox.DiffWorkspace(ctx, runner, ws, "--output=/tmp/x", base, 100)
		Expect(err).To(HaveOccurred())
		_, err = sandbox.ReadWorkspaceFile(ctx, runner, ws, "HEAD", "plain.txt", 100)
		Expect(err).To(HaveOccurred())
	})

	Describe("WorkspaceMergeBase", func() {
		var upstream string

		// The base branch gets a commit of its own, and the agent's branch
		// gets one and merges the base branch.
		BeforeEach(func() {
			git(ws, "checkout", "-q", "-b", "upstream")
			writeFile(ws, "upstream.txt", "upstream\n", 0o644)
			git(ws, "add", "upstream.txt")
			git(ws, "commit", "-q", "-m", "upstream")
			upstream = gitOut(ws, "rev-parse", "HEAD")
			git(ws, "update-ref", "refs/remotes/origin/main", upstream)
			git(ws, "checkout", "-q", "main")
			writeFile(ws, "work.txt", "work\n", 0o644)
			git(ws, "add", "work.txt")
			git(ws, "commit", "-q", "-m", "work")
		})

		It("finds the merge base with the first upstream the guest has", func() {
			mb, err := sandbox.WorkspaceMergeBase(ctx, runner, ws, []string{upstream, "refs/remotes/origin/main"})
			Expect(err).NotTo(HaveOccurred())
			Expect(mb).To(Equal(base), "the base branch is not merged yet")

			git(ws, "merge", "-q", "--no-ff", "--no-edit", "refs/remotes/origin/main")
			missing := "0123456789abcdef0123456789abcdef01234567"
			mb, err = sandbox.WorkspaceMergeBase(ctx, runner, ws, []string{missing, "refs/remotes/origin/main"})
			Expect(err).NotTo(HaveOccurred())
			Expect(mb).To(Equal(upstream), "a missing commit is skipped, and the merge moves the base")

			By("diffing only the work against it")
			tree, err := sandbox.SnapshotWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
			d, err := sandbox.DiffWorkspace(ctx, runner, ws, mb, tree, 1<<20)
			Expect(err).NotTo(HaveOccurred())
			Expect(d.Paths).To(Equal([]string{"work.txt"}))
		})

		It("returns nothing when no upstream shares an ancestor with HEAD", func() {
			git(ws, "checkout", "-q", "--orphan", "other")
			git(ws, "commit", "-q", "-m", "unrelated")
			other := gitOut(ws, "rev-parse", "HEAD")
			git(ws, "checkout", "-q", "main")
			mb, err := sandbox.WorkspaceMergeBase(ctx, runner, ws, []string{other, "refs/remotes/origin/missing"})
			Expect(err).NotTo(HaveOccurred())
			Expect(mb).To(BeEmpty())
		})

		It("refuses an upstream that git would read as an option", func() {
			_, err := sandbox.WorkspaceMergeBase(ctx, runner, ws, []string{"--output=/tmp/x"})
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("ReadWorkspaceFile", func() {
		var tree string

		BeforeEach(func() {
			makeChanges()
			Expect(os.WriteFile(filepath.Join(ws, "binary.bin"), []byte{0x00, 0xff, 0xfe, 'a', 0x80}, 0o644)).To(Succeed())
			var err error
			tree, err = sandbox.SnapshotWorkspace(ctx, runner, ws)
			Expect(err).NotTo(HaveOccurred())
		})

		read := func(path string, limit int) sandbox.TreeFile {
			GinkgoHelper()
			f, err := sandbox.ReadWorkspaceFile(ctx, runner, ws, tree, path, limit)
			Expect(err).NotTo(HaveOccurred())
			return f
		}

		It("reads a changed file with its mode", func() {
			f := read("plain.txt", 1000)
			Expect(f.Exists).To(BeTrue())
			Expect(f.Mode).To(Equal("100644"))
			Expect(string(f.Content)).To(Equal("updated\n"))
			Expect(f.Size).To(Equal(int64(8)))
			Expect(f.Truncated).To(BeFalse())

			Expect(read("new.sh", 1000).Mode).To(Equal("100755"))
			Expect(string(read("docs/guide.md", 1000).Content)).To(Equal("guide\n"))
		})

		It("gives a symlink's target and does not follow it", func() {
			f := read("link", 1000)
			Expect(f.Mode).To(Equal("120000"))
			Expect(string(f.Content)).To(Equal("plain.txt"))
		})

		It("reports a deleted, missing, ignored or directory path as absent", func() {
			for _, path := range []string{"stale.txt", "nope.txt", "build.log", "docs"} {
				Expect(read(path, 1000).Exists).To(BeFalse(), path)
			}
		})

		It("keeps bytes that are not UTF-8", func() {
			Expect(read("binary.bin", 1000).Content).To(Equal([]byte{0x00, 0xff, 0xfe, 'a', 0x80}))
		})

		It("cuts the content at the limit", func() {
			f := read("plain.txt", 3)
			Expect(string(f.Content)).To(Equal("upd"))
			Expect(f.Size).To(Equal(int64(8)))
			Expect(f.Truncated).To(BeTrue())
		})

		It("refuses a path outside the repository", func() {
			_, err := sandbox.ReadWorkspaceFile(ctx, runner, ws, tree, "../plain.txt", 100)
			Expect(err).To(MatchError(sandbox.ErrInvalidRepoPath))
		})
	})
})

var _ = DescribeTable("ValidateRepoPath",
	func(path string, valid bool) {
		err := sandbox.ValidateRepoPath(path)
		if valid {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(MatchError(sandbox.ErrInvalidRepoPath))
		}
	},
	Entry("a file at the root", "README.md", true),
	Entry("a nested file", "a/b/c.go", true),
	Entry("a name with dots", "a/..b/c..", true),
	Entry("a name with a pattern character", "a*b", true),
	Entry("an empty path", "", false),
	Entry("an absolute path", "/etc/passwd", false),
	Entry("a parent part", "../x", false),
	Entry("a parent part inside", "a/../../x", false),
	Entry("a current part", "./x", false),
	Entry("an empty part", "a//b", false),
	Entry("a trailing slash", "a/", false),
	Entry("a NUL byte", "a\x00b", false),
	Entry("only dots", "..", false),
)
