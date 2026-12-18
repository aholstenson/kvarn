package orchestrator

import (
	"encoding/json"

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
