package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/sandbox"
)

var _ = Describe("stored chat conversations", func() {
	It("keeps the guest's head with the checkpoint", func() {
		blob, err := encodeConversation("wip1", "head1", []byte(`{"turns":2}`), consumedMessages{Prompt: true, MessagesThrough: 7})
		Expect(err).NotTo(HaveOccurred())

		got, err := decodeConversation(blob)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.checkpoint).To(Equal("wip1"))
		Expect(got.head).To(Equal("head1"))
		Expect(string(got.state)).To(Equal(`{"turns":2}`))
		Expect(got.consumed).To(Equal(consumedMessages{Prompt: true, MessagesThrough: 7}))
	})

	It("reads a conversation stored before the head was stored", func() {
		data, err := json.Marshal(map[string]any{
			"format":     2,
			"checkpoint": "cp1",
			"state":      []byte(`{"turns":1}`),
			"consumed":   consumedMessages{Prompt: true, MessagesThrough: 3},
		})
		Expect(err).NotTo(HaveOccurred())
		blob, err := gzipBytes(data)
		Expect(err).NotTo(HaveOccurred())

		got, err := decodeConversation(blob)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.checkpoint).To(Equal("cp1"))
		Expect(got.head).To(BeEmpty())
		Expect(got.consumed.MessagesThrough).To(Equal(int64(3)))
	})
})

var _ = Describe("the tree a submit delivers", func() {
	It("refuses a commit whose tree is not the validated tree", func() {
		ctx := context.Background()
		dir := GinkgoT().TempDir()
		chatGitRun(dir, "init", "-q", "-b", "main")
		Expect(os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644)).To(Succeed())
		chatGitRun(dir, "add", "a.txt")
		chatGitRun(dir, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "Add a")
		validated := chatGitRun(dir, "rev-parse", "HEAD^{tree}")
		checked := chatGitRun(dir, "rev-parse", "HEAD")
		Expect(os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
		chatGitRun(dir, "add", "b.txt")
		chatGitRun(dir, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "Add b")
		changed := chatGitRun(dir, "rev-parse", "HEAD")

		Expect(checkDeliveredTree(ctx, dir, checked, validated)).To(Succeed())
		err := checkDeliveredTree(ctx, dir, changed, validated)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("does not hold the work that passed validation"))
	})
})

var _ = Describe("what a guest says its workspace is", func() {
	var (
		ctx                       context.Context
		dir                       string
		base, head, wip, otherWIP string
		secret                    string
	)
	commit := func(file string) string {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644)).To(Succeed())
		chatGitRun(dir, "add", file)
		chatGitRun(dir, "-c", "commit.gpgsign=false", "commit", "-q", "-m", "Add "+file)
		return chatGitRun(dir, "rev-parse", "HEAD")
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		chatGitRun(dir, "init", "-q", "-b", "main")
		base = commit("base.txt")
		head = commit("head.txt")
		wip = commit("wip.txt")
		otherWIP = commit("more.txt")
		chatGitRun(dir, "checkout", "-q", "-b", "secret", base)
		secret = commit("secret.txt")
	})

	It("accepts a head that the bundle brought, with its WIP on top", func() {
		chatGitRun(dir, "update-ref", guestImportPrefix+"head", head)
		Expect(verifyGuestSnapshot(ctx, dir, sandbox.WorkspaceSnapshot{Head: head, WIP: wip}, []string{base})).To(Succeed())
	})

	It("accepts a head that a known commit reaches", func() {
		Expect(verifyGuestSnapshot(ctx, dir, sandbox.WorkspaceSnapshot{Head: base}, []string{head})).To(Succeed())
	})

	It("refuses a WIP commit whose parent is not the head", func() {
		chatGitRun(dir, "update-ref", guestImportPrefix+"head", head)
		err := verifyGuestSnapshot(ctx, dir, sandbox.WorkspaceSnapshot{Head: head, WIP: otherWIP}, nil)
		Expect(err).To(MatchError(ContainSubstring("only parent")))
	})

	It("refuses a head that is neither in the bundle nor known", func() {
		err := verifyGuestSnapshot(ctx, dir, sandbox.WorkspaceSnapshot{Head: secret}, []string{head})
		Expect(err).To(MatchError(ContainSubstring("not a commit of this run")))
	})

	It("refuses a head that differs from the one the bundle brought", func() {
		chatGitRun(dir, "update-ref", guestImportPrefix+"head", head)
		err := verifyGuestSnapshot(ctx, dir, sandbox.WorkspaceSnapshot{Head: base}, []string{head})
		Expect(err).To(MatchError(ContainSubstring("bundle names the head")))
	})
})
