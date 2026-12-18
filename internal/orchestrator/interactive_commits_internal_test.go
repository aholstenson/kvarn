package orchestrator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
