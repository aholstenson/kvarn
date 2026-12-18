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

var _ = Describe("CommitTree", func() {
	var (
		ctx  context.Context
		repo string
		base string
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		Expect(os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)).To(Succeed())
		runGit(repo, "add", "a.txt")
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "base")
		base = runGit(repo, "rev-parse", "HEAD")
	})

	// hashTree writes a tree with the given files from raw bytes, with no
	// filter or conversion, and returns it.
	hashTree := func(files map[string]string) string {
		GinkgoHelper()
		index := filepath.Join(GinkgoT().TempDir(), "index")
		for name, content := range files {
			src := filepath.Join(GinkgoT().TempDir(), "blob")
			Expect(os.WriteFile(src, []byte(content), 0o644)).To(Succeed())
			blob := runGit(repo, "hash-object", "-w", "--no-filters", src)
			gitWithIndex(repo, index, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+name)
		}
		return gitWithIndex(repo, index, "write-tree")
	}

	It("commits the exact tree, whatever the attributes and filters of the repository say", func() {
		// The repository's own config has a filter that changes content, and
		// the tree asks for it and for CRLF line ends. A commit through the
		// worktree would change both files.
		runGit(repo, "config", "filter.upper.clean", "tr a-z A-Z")
		runGit(repo, "config", "filter.upper.smudge", "cat")
		runGit(repo, "config", "filter.upper.required", "true")
		tree := hashTree(map[string]string{
			".gitattributes": "* text eol=crlf filter=upper\n",
			"a.txt":          "a\n",
			"crlf.txt":       "one\r\ntwo\r\n",
		})

		sha, err := scmgit.CommitTree(ctx, scmgit.TreeCommitOpts{
			RepoDir: repo, Branch: "kvarn/work", Tree: tree,
			Message: "Apply remaining agent changes\n\nTrailer: yes\n", AuthorName: "kvarn", AuthorEmail: "kvarn@noreply",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(runGit(repo, "rev-parse", sha+"^{tree}")).To(Equal(tree))
		Expect(runGit(repo, "rev-parse", sha+"^")).To(Equal(base))
		Expect(runGit(repo, "rev-parse", "refs/heads/kvarn/work")).To(Equal(sha))
		Expect(runGit(repo, "symbolic-ref", "HEAD")).To(Equal("refs/heads/kvarn/work"))
		Expect(runGit(repo, "log", "-n", "1", "--format=%an <%ae>|%cn <%ce>|%s", sha)).To(Equal("kvarn <kvarn@noreply>|kvarn <kvarn@noreply>|Apply remaining agent changes"))
		Expect(runGit(repo, "log", "-n", "1", "--format=%b", sha)).To(Equal("Trailer: yes"))
		Expect(runGit(repo, "cat-file", "-p", sha+":crlf.txt")).To(Equal("one\r\ntwo"))
	})

	It("takes the tree of a commit", func() {
		tree := hashTree(map[string]string{"b.txt": "b\n"})
		other := runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "commit-tree", "--no-gpg-sign", "-m", "other", tree)

		sha, err := scmgit.CommitTree(ctx, scmgit.TreeCommitOpts{
			RepoDir: repo, Branch: "work", Tree: other, Message: "m", AuthorName: "kvarn", AuthorEmail: "kvarn@noreply",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(runGit(repo, "rev-parse", sha+"^{tree}")).To(Equal(tree))
	})

	It("makes no commit when HEAD has the tree already", func() {
		sha, err := scmgit.CommitTree(ctx, scmgit.TreeCommitOpts{
			RepoDir: repo, Branch: "work", Tree: base, Message: "m", AuthorName: "kvarn", AuthorEmail: "kvarn@noreply",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(sha).To(Equal(base))
		Expect(runGit(repo, "rev-parse", "refs/heads/work")).To(Equal(base))
	})
})

// gitWithIndex runs git in dir with index as its index file.
func gitWithIndex(dir, index string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index)
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}
