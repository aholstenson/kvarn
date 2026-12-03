package session

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("submit_result payload codec", func() {
	roundTrip := func(in SubmitResultEvent) Event {
		GinkgoHelper()
		kind, payload, durable, err := encodeEvent(in)
		Expect(err).NotTo(HaveOccurred())
		Expect(durable).To(BeTrue())
		Expect(kind).To(Equal(kindSubmitResult))
		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		return ev
	}

	It("round-trips a delivered submit as a durable event", func() {
		in := SubmitResultEvent{
			SessionID: "s1", SubmitID: "abc", Outcome: SubmitDelivered,
			Message:        "Submitted: https://github.com/test/repo/pull/1",
			PullRequestURL: "https://github.com/test/repo/pull/1", PullRequestCreated: true,
			Branch: "kvarn/add-greeting", Commit: "0123abcd",
		}
		Expect(roundTrip(in)).To(Equal(in))
	})

	It("round-trips a scheduled retry with its times", func() {
		next := time.Now().Add(time.Minute).UTC().Truncate(time.Microsecond)
		in := SubmitResultEvent{
			SessionID: "s1", SubmitID: "abc", Outcome: SubmitRetryScheduled,
			Message:  "Delivery failed (bad gateway); retrying in 30s (attempt 2), until 18:00 UTC",
			Attempts: 1, NextAttemptAt: next, Deadline: next.Add(6 * time.Hour),
		}
		Expect(roundTrip(in)).To(Equal(in))
	})

	It("keeps unset times unset", func() {
		ev := roundTrip(SubmitResultEvent{SessionID: "s1", Outcome: SubmitDeliveryFailed, Message: "Delivery dropped"})
		res := ev.(SubmitResultEvent)
		Expect(res.NextAttemptAt.IsZero()).To(BeTrue())
		Expect(res.Deadline.IsZero()).To(BeTrue())
		Expect(res.SubmitID).To(BeEmpty())
	})

	It("trims a message too large for the payload cap", func() {
		_, payload, _, err := encodeEvent(SubmitResultEvent{
			SessionID: "s1", SubmitID: "abc", Outcome: SubmitDeliveryFailed,
			Message: "Delivery failed: " + strings.Repeat("x", payloadCap*2),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(len(payload)).To(BeNumerically("<=", payloadCap))

		ev, err := decodeEvent(kindSubmitResult, payload)
		Expect(err).NotTo(HaveOccurred())
		res := ev.(SubmitResultEvent)
		Expect(res.Message).To(HavePrefix("Delivery failed: xxx"))
		Expect(res.Message).To(HaveSuffix(truncationMarker))
		Expect(res.SubmitID).To(Equal("abc"))
	})

	It("treats every outcome but a scheduled retry as final", func() {
		for _, o := range []SubmitOutcome{
			SubmitDelivered, SubmitNothingNew, SubmitNothingDelivered, SubmitStopped,
			SubmitFailed, SubmitDeliveryFailed, SubmitCancelled, SubmitInterrupted,
		} {
			Expect(o.Final()).To(BeTrue(), string(o))
		}
		Expect(SubmitRetryScheduled.Final()).To(BeFalse())
	})
})
