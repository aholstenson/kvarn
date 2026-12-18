package git_test

import (
	"context"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

const (
	guestName  = "kvarn"
	guestEmail = "kvarn@example.com"
	gitlinkA   = "1111111111111111111111111111111111111111"
	gitlinkB   = "2222222222222222222222222222222222222222"
	gitlinkC   = "3333333333333333333333333333333333333333"
	lfsPointer = "version https://git-lfs.github.com/spec/v1\n" +
		"oid sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393\n" +
		"size 12345\n"
)

// gitWith runs git in dir with extra environment and stdin, and fails the
// spec if it does not succeed.
func gitWith(dir string, env []string, stdin string, args ...string) string {
	GinkgoHelper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// identityEnv makes git record name and email as both author and committer.
func identityEnv(name, email string) []string {
	return []string{
		"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email,
	}
}

// commitAs commits the staged changes as the guest identity, with env on top.
func commitAs(dir, msg string, env ...string) string {
	GinkgoHelper()
	gitWith(dir, append(identityEnv(guestName, guestEmail), env...), "",
		"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-q", "-m", msg)
	return runGit(dir, "rev-parse", "HEAD")
}

func writeFile(dir, name, content string) {
	GinkgoHelper()
	Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)).To(Succeed())
	runGit(dir, "add", "--", name)
}

func setGitlink(dir, path, oid string) {
	GinkgoHelper()
	runGit(dir, "update-index", "--add", "--cacheinfo", "160000,"+oid+","+path)
}

var _ = Describe("CheckCommits", func() {
	var (
		ctx    context.Context
		repo   string
		base   string
		policy scmgit.CommitPolicy
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		writeFile(repo, "a.txt", "a\n")
		setGitlink(repo, "sub", gitlinkA)
		base = commitAs(repo, "base", identityEnv("Upstream", "up@example.com")...)
		policy = scmgit.CommitPolicy{Identity: scmgit.CommitIdentity{Name: guestName, Email: guestEmail}}
	})

	check := func(exclude ...string) []scmgit.CommitViolation {
		GinkgoHelper()
		v, err := scmgit.CheckCommits(ctx, repo, "HEAD", exclude, policy)
		Expect(err).NotTo(HaveOccurred())
		return v
	}

	It("accepts a clean range", func() {
		writeFile(repo, "b.txt", "b\n")
		commitAs(repo, "add b")
		writeFile(repo, "a.txt", "changed\n")
		commitAs(repo, "change a")
		Expect(check(base)).To(BeEmpty())
	})

	It("refuses a gitlink that a plain commit adds", func() {
		setGitlink(repo, "other", gitlinkB)
		sha := commitAs(repo, "add other")
		v := check(base)
		Expect(v).To(HaveLen(1))
		Expect(v[0].Commit).To(Equal(sha))
		Expect(v[0].Subject).To(Equal("add other"))
		Expect(v[0].Reason).To(ContainSubstring(`adds the submodule "other"`))
	})

	It("refuses a gitlink that a plain commit moves or removes", func() {
		setGitlink(repo, "sub", gitlinkB)
		commitAs(repo, "move sub")
		runGit(repo, "rm", "-q", "--cached", "sub")
		commitAs(repo, "remove sub")
		v := check(base)
		Expect(v).To(HaveLen(2))
		Expect(v[0].Reason).To(ContainSubstring(`moves the submodule "sub"`))
		Expect(v[1].Reason).To(ContainSubstring(`removes the submodule "sub"`))
	})

	It("accepts gitlink changes when the policy allows them", func() {
		setGitlink(repo, "other", gitlinkB)
		commitAs(repo, "add other")
		policy.AllowSubmoduleChanges = true
		Expect(check(base)).To(BeEmpty())
	})

	Context("with a merge", func() {
		var sideTip string

		BeforeEach(func() {
			runGit(repo, "checkout", "-q", "-b", "develop")
			setGitlink(repo, "sub", gitlinkB)
			sideTip = commitAs(repo, "move sub upstream", identityEnv("Upstream", "up@example.com")...)
			runGit(repo, "checkout", "-q", "main")
			writeFile(repo, "b.txt", "b\n")
			commitAs(repo, "add b")
		})

		It("accepts a merge that brings in the other parent's gitlink move", func() {
			gitWith(repo, identityEnv(guestName, guestEmail), "",
				"merge", "-q", "--no-ff", "--no-edit", "develop")
			Expect(runGit(repo, "rev-parse", "HEAD:sub")).To(Equal(gitlinkB))
			Expect(check(base, sideTip)).To(BeEmpty())
		})

		It("refuses a merge whose result is a gitlink of no parent", func() {
			gitWith(repo, identityEnv(guestName, guestEmail), "",
				"merge", "-q", "--no-ff", "--no-commit", "develop")
			setGitlink(repo, "sub", gitlinkC)
			sha := commitAs(repo, "merge develop")
			v := check(base, sideTip)
			Expect(v).To(HaveLen(1))
			Expect(v[0].Commit).To(Equal(sha))
			Expect(v[0].Reason).To(ContainSubstring(`moves the submodule "sub"`))
		})

		It("checks the merged commits that exclude does not cover", func() {
			gitWith(repo, identityEnv(guestName, guestEmail), "",
				"merge", "-q", "--no-ff", "--no-edit", "develop")
			v := check(base)
			Expect(v).To(ContainElement(HaveField("Commit", sideTip)))
		})
	})

	It("refuses a foreign author", func() {
		sha := commitAs(repo, "by someone", "GIT_AUTHOR_NAME=Someone", "GIT_AUTHOR_EMAIL=some@example.com")
		v := check(base)
		Expect(v).To(HaveLen(1))
		Expect(v[0].Commit).To(Equal(sha))
		Expect(v[0].Reason).To(ContainSubstring("the author is"))
		Expect(v[0].Reason).To(ContainSubstring("some@example.com"))
	})

	It("refuses a foreign committer", func() {
		commitAs(repo, "committed by someone", "GIT_COMMITTER_EMAIL=other@example.com")
		v := check(base)
		Expect(v).To(HaveLen(1))
		Expect(v[0].Reason).To(ContainSubstring("the committer is"))
		Expect(v[0].Reason).To(ContainSubstring("other@example.com"))
	})

	It("accepts other identities when the policy allows them", func() {
		commitAs(repo, "by someone", "GIT_AUTHOR_NAME=Someone", "GIT_COMMITTER_NAME=Other")
		policy.AllowOtherIdentities = true
		Expect(check(base)).To(BeEmpty())
	})

	It("needs an identity when other identities are not allowed", func() {
		policy.Identity = scmgit.CommitIdentity{}
		_, err := scmgit.CheckCommits(ctx, repo, "HEAD", []string{base}, policy)
		Expect(err).To(HaveOccurred())
	})

	It("refuses a Git LFS pointer", func() {
		writeFile(repo, "big.bin", lfsPointer)
		writeFile(repo, "large.txt", strings.Repeat("version https://git-lfs.github.com/spec/v1\n", 100))
		sha := commitAs(repo, "add a pointer")
		v := check(base)
		Expect(v).To(HaveLen(1))
		Expect(v[0].Commit).To(Equal(sha))
		Expect(v[0].Reason).To(ContainSubstring(`"big.bin" is a Git LFS pointer`))
	})

	It("accepts a commit that removes a Git LFS pointer", func() {
		writeFile(repo, "big.bin", lfsPointer)
		commitAs(repo, "add a pointer", identityEnv("Upstream", "up@example.com")...)
		start := runGit(repo, "rev-parse", "HEAD")
		runGit(repo, "rm", "-q", "big.bin")
		commitAs(repo, "remove the pointer")
		Expect(check(start)).To(BeEmpty())
	})

	It("checks a root commit", func() {
		v := check()
		Expect(v).To(HaveLen(3))
		Expect(v[2].Reason).To(ContainSubstring(`adds the submodule "sub"`))
	})
})

var _ = Describe("IsAncestor and RecentSubjects", func() {
	var (
		ctx  context.Context
		repo string
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		for _, s := range []string{"feat: one", "fix: two", "chore: three"} {
			commitAs(repo, s)
		}
	})

	It("tells an ancestor from a commit that is not one", func() {
		Expect(scmgit.IsAncestor(ctx, repo, "HEAD~2", "HEAD")).To(BeTrue())
		Expect(scmgit.IsAncestor(ctx, repo, "HEAD", "HEAD")).To(BeTrue())
		Expect(scmgit.IsAncestor(ctx, repo, "HEAD", "HEAD~1")).To(BeFalse())
		_, err := scmgit.IsAncestor(ctx, repo, "no-such-ref", "HEAD")
		Expect(err).To(HaveOccurred())
	})

	It("lists the newest non-merge subjects on the first-parent line", func() {
		runGit(repo, "checkout", "-q", "-b", "side", "HEAD~1")
		commitAs(repo, "side: hidden")
		runGit(repo, "checkout", "-q", "main")
		gitWith(repo, identityEnv(guestName, guestEmail), "", "merge", "-q", "--no-ff", "-m", "Merge side", "side")
		commitAs(repo, "feat: four")

		Expect(scmgit.RecentSubjects(ctx, repo, "main", 3)).
			To(Equal([]string{"feat: four", "chore: three", "fix: two"}))
		Expect(scmgit.RecentSubjects(ctx, repo, "main", 10)).To(HaveLen(4))
		Expect(scmgit.RecentSubjects(ctx, repo, "main", 0)).To(BeEmpty())
	})
})

var _ = Describe("Bundles", func() {
	var (
		ctx   context.Context
		tmp   string
		host  string
		guest string
		base  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		tmp = GinkgoT().TempDir()
		host = filepath.Join(tmp, "host")
		runGit(tmp, "init", "-q", "-b", "main", host)
		writeFile(host, "a.txt", "a\n")
		base = commitAs(host, "base")

		guest = filepath.Join(tmp, "guest")
		runGit(tmp, "clone", "-q", host, guest)
	})

	bundle := func(name string, revs ...string) string {
		GinkgoHelper()
		path := filepath.Join(tmp, name)
		runGit(guest, append([]string{"bundle", "create", "-q", path}, revs...)...)
		return path
	}

	It("fetches the guest's commits into the given refs", func() {
		writeFile(guest, "b.txt", "b\n")
		tip := commitAs(guest, "add b")
		path := bundle("ok.bundle", "main", "^"+base)

		Expect(scmgit.VerifyBundle(ctx, host, path)).To(Succeed())
		Expect(scmgit.FetchBundle(ctx, host, path, []string{"+refs/heads/main:refs/kvarn/head"})).To(Succeed())
		Expect(runGit(host, "rev-parse", "refs/kvarn/head")).To(Equal(tip))
		Expect(runGit(host, "for-each-ref", "--format=%(refname)", "refs/tags")).To(BeEmpty())
	})

	It("refuses a bundle whose prerequisites the host does not hold", func() {
		writeFile(guest, "b.txt", "b\n")
		commitAs(guest, "add b")
		writeFile(guest, "c.txt", "c\n")
		commitAs(guest, "add c")
		path := bundle("thin.bundle", "main", "^HEAD~1")

		Expect(scmgit.VerifyBundle(ctx, host, path)).NotTo(Succeed())
		Expect(scmgit.FetchBundle(ctx, host, path, []string{"+refs/heads/main:refs/kvarn/head"})).NotTo(Succeed())
		Expect(exec.Command("git", "-C", host, "rev-parse", "--verify", "--quiet", "refs/kvarn/head").Run()).NotTo(Succeed())
	})

	It("refuses a bundle with an object that fsck rejects", func() {
		blob := gitWith(guest, nil, "evil\n", "hash-object", "-w", "--stdin")
		raw, err := hex.DecodeString(blob)
		Expect(err).NotTo(HaveOccurred())
		tree := gitWith(guest, nil, "100644 .git\x00"+string(raw),
			"hash-object", "-w", "-t", "tree", "--literally", "--stdin")
		commit := gitWith(guest, identityEnv(guestName, guestEmail), "",
			"commit-tree", tree, "-p", base, "-m", "evil")
		runGit(guest, "update-ref", "refs/heads/evil", commit)
		path := bundle("evil.bundle", "evil", "^"+base)

		err = scmgit.FetchBundle(ctx, host, path, []string{"+refs/heads/evil:refs/kvarn/head"})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("check bundle objects"))
		Expect(exec.Command("git", "-C", host, "rev-parse", "--verify", "--quiet", "refs/kvarn/head").Run()).NotTo(Succeed())
		Expect(exec.Command("git", "-C", host, "cat-file", "-e", commit).Run()).NotTo(Succeed())
		leftovers, err := filepath.Glob(filepath.Join(host, ".git", "objects", "kvarn-incoming-*"))
		Expect(err).NotTo(HaveOccurred())
		Expect(leftovers).To(BeEmpty())
	})

	It("refuses a file that is not a bundle", func() {
		path := filepath.Join(tmp, "junk.bundle")
		Expect(os.WriteFile(path, []byte("not a bundle\n"), 0o644)).To(Succeed())
		Expect(scmgit.VerifyBundle(ctx, host, path)).NotTo(Succeed())
	})
})

var _ = Describe("CreateBundle", func() {
	var (
		ctx   context.Context
		tmp   string
		host  string
		guest string
		base  string
	)

	BeforeEach(func() {
		ctx = context.Background()
		tmp = GinkgoT().TempDir()
		host = filepath.Join(tmp, "host")
		runGit(tmp, "init", "-q", "-b", "main", host)
		writeFile(host, "a.txt", "a\n")
		base = commitAs(host, "base")

		guest = filepath.Join(tmp, "guest")
		runGit(tmp, "clone", "-q", host, guest)
	})

	It("bundles a commit without the commits the receiver has", func() {
		writeFile(host, "b.txt", "b\n")
		tip := commitAs(host, "add b")
		path := filepath.Join(tmp, "out.bundle")
		missing := strings.Repeat("e", 40)

		Expect(scmgit.CreateBundle(ctx, host, path, "refs/kvarn/adopt", tip, []string{base, missing, ""})).To(Succeed())
		Expect(exec.Command("git", "-C", host, "rev-parse", "--verify", "--quiet", "refs/kvarn/adopt").Run()).NotTo(Succeed(),
			"the temporary ref is removed")

		runGit(guest, "fetch", "-q", path, "+refs/kvarn/adopt:refs/remotes/kvarn/adopt")
		Expect(runGit(guest, "rev-parse", "refs/remotes/kvarn/adopt")).To(Equal(tip))
		header, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(header)).To(ContainSubstring("-" + base))
	})

	It("fails when the receiver has the commit already", func() {
		path := filepath.Join(tmp, "empty.bundle")
		Expect(scmgit.CreateBundle(ctx, host, path, "refs/kvarn/adopt", base, []string{base})).NotTo(Succeed())
	})

	It("refuses a ref that is not a full ref name", func() {
		Expect(scmgit.CreateBundle(ctx, host, filepath.Join(tmp, "x.bundle"), "adopt", base, nil)).NotTo(Succeed())
	})
})
