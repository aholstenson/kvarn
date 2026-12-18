package orchestrator

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ready commits", func() {
	var (
		ctx    context.Context
		repo   string
		start  string
		merged string
	)

	commit := func(file string) string {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(repo, file), []byte(file+"\n"), 0o644)).To(Succeed())
		chatGitRun(repo, "add", file)
		chatGitRun(repo, "-c", "commit.gpgsign=false", "commit", "-q", "-m", file)
		return chatGitRun(repo, "rev-parse", "HEAD")
	}

	BeforeEach(func() {
		ctx = context.Background()
		repo = GinkgoT().TempDir()
		chatGitRun(repo, "init", "-q", "-b", "main")
		commit("a.txt")
		chatGitRun(repo, "checkout", "-q", "-b", "base")
		commit("b.txt")
		chatGitRun(repo, "checkout", "-q", "main")
		start = commit("c.txt")
		chatGitRun(repo, "-c", "commit.gpgsign=false", "merge", "-q", "--no-ff", "-m", "Merge base", "base")
		merged = chatGitRun(repo, "rev-parse", "HEAD")
	})

	It("marks a delivery whose only own commit is a merge", func() {
		var req deliveryRequest
		Expect(readyCommits{from: start, head: merged, checkpoint: merged}.prepare(ctx, repo, &req)).To(Succeed())
		Expect(req.ownCommits).To(BeTrue())
		Expect(req.onlyMerges).To(BeTrue())
	})

	It("does not mark a merge with changes after it", func() {
		var req deliveryRequest
		head := commit("d.txt")
		Expect(readyCommits{from: start, head: head, checkpoint: head}.prepare(ctx, repo, &req)).To(Succeed())
		Expect(req.onlyMerges).To(BeFalse())
	})

	It("does not mark a merge with uncommitted changes", func() {
		var req deliveryRequest
		wip := commit("d.txt")
		Expect(readyCommits{from: start, head: merged, checkpoint: wip}.prepare(ctx, repo, &req)).To(Succeed())
		Expect(req.onlyMerges).To(BeFalse())
	})
})
