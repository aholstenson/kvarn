package git_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

var _ = Describe("DeleteRemoteBranch", func() {
	var (
		ctx     context.Context
		tmpDir  string
		bareDir string
		seed    string
		pushed  string
	)

	// commit adds a commit on the seed's current branch and pushes it as
	// branch.
	commit := func(name, branch string) string {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(seed, name), []byte(name+"\n"), 0o644)).To(Succeed())
		runGit(seed, "add", "-A")
		runGit(seed, "commit", "-m", "add "+name)
		runGit(seed, "push", "origin", "HEAD:refs/heads/"+branch)
		return runGit(seed, "rev-parse", "HEAD")
	}

	hasBranch := func(branch string) bool {
		GinkgoHelper()
		return runGit(bareDir, "for-each-ref", "--format=%(refname)", "refs/heads/"+branch) != ""
	}

	deleteBranch := func(branch, sha string) (scmgit.RemoteBranchDeletion, error) {
		return scmgit.DeleteRemoteBranch(ctx, scmgit.DeleteRemoteBranchOpts{
			RemoteURL: bareDir,
			Branch:    branch,
			Commit:    sha,
		})
	}

	BeforeEach(func() {
		ctx = context.Background()
		tmpDir = GinkgoT().TempDir()
		bareDir = filepath.Join(tmpDir, "bare.git")
		runGit(tmpDir, "init", "--bare", "-b", "main", bareDir)
		seed = filepath.Join(tmpDir, "seed")
		runGit(tmpDir, "clone", bareDir, seed)
		runGit(seed, "config", "user.email", "test@test.com")
		runGit(seed, "config", "user.name", "Test")
		commit("base.txt", "main")
		pushed = commit("work.txt", "kvarn/work")
	})

	It("deletes a branch that still points at the commit", func() {
		got, err := deleteBranch("kvarn/work", pushed)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(scmgit.RemoteBranchDeleted))
		Expect(hasBranch("kvarn/work")).To(BeFalse())
		Expect(hasBranch("main")).To(BeTrue())
	})

	It("reports a branch the remote does not have as gone", func() {
		runGit(bareDir, "update-ref", "-d", "refs/heads/kvarn/work")

		got, err := deleteBranch("kvarn/work", pushed)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(scmgit.RemoteBranchGone))
	})

	It("keeps a branch that somebody pushed to", func() {
		moved := commit("more.txt", "kvarn/work")

		got, err := deleteBranch("kvarn/work", pushed)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(scmgit.RemoteBranchMoved))
		Expect(runGit(bareDir, "rev-parse", "refs/heads/kvarn/work")).To(Equal(moved))
	})

	It("matches the branch name exactly, not by its last components", func() {
		other := commit("nested.txt", "team/kvarn/work")
		runGit(bareDir, "update-ref", "-d", "refs/heads/kvarn/work")

		got, err := deleteBranch("kvarn/work", other)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(scmgit.RemoteBranchGone))
		Expect(hasBranch("team/kvarn/work")).To(BeTrue())
	})

	It("returns a permanent error when the remote refuses the delete", func() {
		hook := filepath.Join(bareDir, "hooks", "pre-receive")
		Expect(os.WriteFile(hook, []byte("#!/bin/sh\necho 'deletes are not allowed' >&2\nexit 1\n"), 0o755)).To(Succeed())

		_, err := deleteBranch("kvarn/work", pushed)
		Expect(err).To(HaveOccurred())
		Expect(scmgit.IsTransientPushError(err)).To(BeFalse())
		Expect(hasBranch("kvarn/work")).To(BeTrue())
	})

	It("refuses a commit that is not a full object id", func() {
		_, err := deleteBranch("kvarn/work", pushed[:12])
		Expect(err).To(HaveOccurred())
		Expect(hasBranch("kvarn/work")).To(BeTrue())
	})

	It("treats a branch spelled like an option as a name", func() {
		got, err := deleteBranch("--upload-pack=touch "+filepath.Join(tmpDir, "pwned"), pushed)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(scmgit.RemoteBranchGone))
		Expect(filepath.Join(tmpDir, "pwned")).NotTo(BeAnExistingFile())
	})
})
