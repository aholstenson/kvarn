package git_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

var _ = Describe("Reading files of a commit", func() {
	var (
		ctx    context.Context
		repo   string
		commit string
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-b", "main")
		for name, content := range map[string]string{"a.txt": "alpha\n", "a*b": "star\n", "--": "dashes\n", "dir/c.txt": "c\n"} {
			path := filepath.Join(repo, name)
			Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
			Expect(os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
		}
		Expect(os.WriteFile(filepath.Join(repo, "run.sh"), []byte("#!/bin/sh\n"), 0o755)).To(Succeed())
		Expect(os.Symlink("a.txt", filepath.Join(repo, "link"))).To(Succeed())
		runGit(repo, "add", "-A")
		runGit(repo, "-c", "user.name=T", "-c", "user.email=t@t", "commit", "-m", "base")
		commit = runGit(repo, "rev-parse", "HEAD")
	})

	read := func(path string, limit int) scmgit.TreeFile {
		GinkgoHelper()
		f, err := scmgit.ReadTreeFile(ctx, repo, commit, path, limit)
		Expect(err).NotTo(HaveOccurred())
		return f
	}

	It("returns the tree of a commit", func() {
		tree, err := scmgit.TreeOf(ctx, repo, commit)
		Expect(err).NotTo(HaveOccurred())
		Expect(tree).To(Equal(runGit(repo, "rev-parse", "HEAD^{tree}")))
	})

	It("reads a file with its mode and size", func() {
		f := read("a.txt", 100)
		Expect(f).To(Equal(scmgit.TreeFile{Exists: true, Mode: "100644", Size: 6, Content: []byte("alpha\n")}))
		Expect(read("run.sh", 100).Mode).To(Equal("100755"))
		Expect(string(read("dir/c.txt", 100).Content)).To(Equal("c\n"))
	})

	It("matches names literally", func() {
		Expect(string(read("a*b", 100).Content)).To(Equal("star\n"))
		Expect(string(read("--", 100).Content)).To(Equal("dashes\n"))
	})

	It("gives a symlink's target", func() {
		f := read("link", 100)
		Expect(f.Mode).To(Equal("120000"))
		Expect(string(f.Content)).To(Equal("a.txt"))
	})

	It("reports a missing path or a directory as absent", func() {
		Expect(read("nope", 100).Exists).To(BeFalse())
		Expect(read("dir", 100).Exists).To(BeFalse())
	})

	It("cuts the content at the limit", func() {
		f := read("a.txt", 2)
		Expect(string(f.Content)).To(Equal("al"))
		Expect(f.Size).To(Equal(int64(6)))
		Expect(f.Truncated).To(BeTrue())
	})
})
