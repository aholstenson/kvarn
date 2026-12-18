package git_test

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	scmgit "github.com/aholstenson/kvarn/internal/scm/git"
)

var _ = Describe("CheckCommits with crafted commits", func() {
	var (
		ctx    context.Context
		repo   string
		base   string
		tree   string
		policy scmgit.CommitPolicy
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		writeFile(repo, "a.txt", "a\n")
		base = commitAs(repo, "base")
		tree = runGit(repo, "rev-parse", "HEAD^{tree}")
		policy = scmgit.CommitPolicy{Identity: scmgit.CommitIdentity{Name: guestName, Email: guestEmail}}
	})

	// craft writes a commit object with the given author and committer
	// lines, as git would not write it, and points main at it.
	craft := func(header string) string {
		GinkgoHelper()
		body := "tree " + tree + "\nparent " + base + "\n" + header + "\ncrafted\n"
		sha := gitWith(repo, nil, body, "hash-object", "-t", "commit", "--literally", "-w", "--stdin")
		runGit(repo, "update-ref", "refs/heads/main", sha)
		return sha
	}
	guest := guestName + " <" + guestEmail + "> 1700000000 +0000"
	// spill is a name that a check which splits a record on the unit
	// separator would read as the guest's name and email.
	spill := guestName + "\x1f" + guestEmail + "\x1f" + guestName + "\x1f" + guestEmail + "\x1f"

	check := func() []scmgit.CommitViolation {
		GinkgoHelper()
		v, err := scmgit.CheckCommits(ctx, repo, "main", []string{base}, policy)
		Expect(err).NotTo(HaveOccurred())
		return v
	}

	It("refuses an author whose name holds a separator", func() {
		sha := craft("author " + spill + "Evil <evil@example.com> 1700000000 +0000\ncommitter " + guest + "\n")
		v := check()
		Expect(v).To(HaveLen(1))
		Expect(v[0].Commit).To(Equal(sha))
		Expect(v[0].Subject).To(Equal("crafted"))
		Expect(v[0].Reason).To(ContainSubstring("the author has a control character"))
	})

	It("refuses a committer whose name holds a separator", func() {
		craft("author " + guest + "\ncommitter " + guestName + "\x1f" + guestEmail + " <evil@example.com> 1700000000 +0000\n")
		v := check()
		Expect(v).To(HaveLen(1))
		Expect(v[0].Reason).To(ContainSubstring("the committer has a control character"))
	})

	It("refuses a control character also when other identities are allowed", func() {
		craft("author " + guest + "\ncommitter Some\x7fone <some@example.com> 1700000000 +0000\n")
		policy.AllowOtherIdentities = true
		v := check()
		Expect(v).To(HaveLen(1))
		Expect(v[0].Reason).To(ContainSubstring("the committer has a control character"))
	})

	It("refuses an identity with a second email", func() {
		craft("author " + guestName + " <" + guestEmail + "> <evil@example.com> 1700000000 +0000\ncommitter " + guest + "\n")
		v := check()
		Expect(v).To(HaveLen(1))
		Expect(v[0].Reason).To(ContainSubstring(`the author is not in the form`))
	})

	It("refuses a commit with two authors", func() {
		craft("author " + guest + "\nauthor Evil <evil@example.com> 1700000000 +0000\ncommitter " + guest + "\n")
		v := check()
		Expect(v).To(HaveLen(1))
		Expect(v[0].Reason).To(ContainSubstring("more than one author"))
	})

	It("refuses a commit without a committer", func() {
		craft("author " + guest + "\n")
		v := check()
		Expect(v).To(HaveLen(1))
		Expect(v[0].Reason).To(ContainSubstring("has no committer"))
	})

	It("accepts a crafted commit with a valid identity and a signature header", func() {
		craft("author " + guest + "\ncommitter " + guest + "\ngpgsig -----BEGIN PGP SIGNATURE-----\n author Evil <evil@example.com> 1 +0000\n -----END PGP SIGNATURE-----\n")
		Expect(check()).To(BeEmpty())
	})
})

var _ = Describe("CheckCommits with many commits", func() {
	var (
		ctx    context.Context
		repo   string
		policy scmgit.CommitPolicy
	)

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		runGit(repo, "init", "-q", "-b", "main")
		policy = scmgit.CommitPolicy{Identity: scmgit.CommitIdentity{Name: guestName, Email: guestEmail}}

		// fast-import makes the commits in one process, which is much
		// faster than one commit command per commit.
		var stream strings.Builder
		for i := 1; i <= scmgit.MaxCheckedCommits+1; i++ {
			content := fmt.Sprintf("%d\n", i)
			fmt.Fprintf(&stream, "commit refs/heads/main\nmark :%d\n", i)
			fmt.Fprintf(&stream, "committer %s <%s> %d +0000\n", guestName, guestEmail, 1700000000+i)
			fmt.Fprintf(&stream, "data %d\ncommit %d\n", len(fmt.Sprintf("commit %d", i)), i)
			if i > 1 {
				fmt.Fprintf(&stream, "from :%d\n", i-1)
			}
			fmt.Fprintf(&stream, "M 100644 inline n.txt\ndata %d\n%s\n", len(content), content)
		}
		gitWith(repo, nil, stream.String(), "fast-import", "--quiet")
	})

	It("checks a range of the largest size", func() {
		root := runGit(repo, "rev-list", "--max-parents=0", "main")
		v, err := scmgit.CheckCommits(ctx, repo, "main", []string{root}, policy)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(BeEmpty())
	})

	It("refuses a range with more commits", func() {
		head := runGit(repo, "rev-parse", "main")
		v, err := scmgit.CheckCommits(ctx, repo, "main", nil, policy)
		Expect(err).NotTo(HaveOccurred())
		Expect(v).To(HaveLen(1))
		Expect(v[0].Commit).To(Equal(head))
		Expect(v[0].Subject).To(Equal(fmt.Sprintf("commit %d", scmgit.MaxCheckedCommits+1)))
		Expect(v[0].Reason).To(ContainSubstring("more than 10000 new commits"))
	})
})
