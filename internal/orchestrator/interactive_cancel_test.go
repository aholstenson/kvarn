package orchestrator_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("Cancelling a chat while it delivers", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	comments := func() []string {
		h.env.forgeInst.mu.Lock()
		defer h.env.forgeInst.mu.Unlock()
		return append([]string(nil), h.env.forgeInst.comments...)
	}
	deliveries := func() int {
		rows, err := h.env.sessionMgr.ListDeliveries(h.ctx)
		Expect(err).NotTo(HaveOccurred())
		return len(rows)
	}

	It("finishes the delivery in the same process", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(2 * time.Second))
		h.env.forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.submit(svc, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("retrying"))

		_, err := svc.CancelJob(h.ctx, &v1.CancelJobRequest{SessionId: id, Reason: "wrong idea"})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateCancelled)

		Eventually(comments, "20s").Should(HaveLen(1))
		Eventually(deliveries, "10s").Should(BeZero())
		Expect(h.session(id).State).To(Equal(session.StateCancelled))
	})

	It("finishes the delivery after a restart", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(2 * time.Second))
		h.env.forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		h.submit(first, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("retrying"))

		_, err := first.CancelJob(h.ctx, &v1.CancelJobRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateCancelled)
		stop(first)
		Expect(deliveries()).To(Equal(1), "the delivery outlives the process")
		Expect(comments()).To(BeEmpty())

		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Eventually(comments, "20s").Should(HaveLen(1))
		Eventually(deliveries, "10s").Should(BeZero())
		Expect(h.session(id).State).To(Equal(session.StateCancelled))
	})
})
