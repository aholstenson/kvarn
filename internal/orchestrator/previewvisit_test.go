package orchestrator

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("The guard on resumes that visits ask for", func() {
	var (
		now time.Time
		v   *chatVisitResumer
	)

	BeforeEach(func() {
		now = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		v = newChatVisitResumer(func() time.Time { return now })
	})

	It("lets one visit resume a chat at a time", func() {
		Expect(v.begin("chat-1")).To(Equal(visitHold))
		Expect(v.begin("chat-1")).To(Equal(visitResuming))
		Expect(v.resuming("chat-1")).To(BeTrue())
		Expect(v.begin("chat-2")).To(Equal(visitHold), "another chat is not held up")

		v.finish("chat-1", false)
		Expect(v.resuming("chat-1")).To(BeFalse())
		Expect(v.failedRecently("chat-1")).To(BeFalse())
	})

	It("remembers a failed resume for a while", func() {
		Expect(v.begin("chat-1")).To(Equal(visitHold))
		v.finish("chat-1", true)
		Expect(v.failedRecently("chat-1")).To(BeTrue())

		now = now.Add(chatVisitRetryDelay - time.Second)
		Expect(v.failedRecently("chat-1")).To(BeTrue())
		now = now.Add(2 * time.Second)
		Expect(v.failedRecently("chat-1")).To(BeFalse())
	})

	It("forgets a failure when a later resume works", func() {
		v.finish("chat-1", true)
		v.finish("chat-1", false)
		Expect(v.failedRecently("chat-1")).To(BeFalse())
	})

	It("limits how many chats visits resume in a window", func() {
		for i := range chatVisitResumeBurst {
			id := string(rune('a' + i))
			Expect(v.begin(id)).To(Equal(visitHold))
			v.finish(id, false)
		}
		Expect(v.begin("one-more")).To(Equal(visitRefused))

		now = now.Add(chatVisitResumeWindow)
		Expect(v.begin("one-more")).To(Equal(visitHold))
	})
})
