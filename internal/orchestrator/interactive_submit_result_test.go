package orchestrator_test

import (
	"errors"
	"io"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

// submitResults lists the SubmitResult events of a session in their order.
func (h *chatHarness) submitResults(id string) []session.SubmitResultEvent {
	var out []session.SubmitResultEvent
	for _, e := range h.events(id) {
		if r, ok := e.(session.SubmitResultEvent); ok {
			out = append(out, r)
		}
	}
	return out
}

// finalResults lists the final SubmitResult events of one submit.
func (h *chatHarness) finalResults(id, submitID string) func() []session.SubmitResultEvent {
	return func() []session.SubmitResultEvent {
		var out []session.SubmitResultEvent
		for _, r := range h.submitResults(id) {
			if r.SubmitID == submitID && r.Outcome.Final() {
				out = append(out, r)
			}
		}
		return out
	}
}

// submitFor submits and returns the ID of the submit.
func (h *chatHarness) submitFor(svc *orchestrator.Service, id string) string {
	GinkgoHelper()
	resp, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
	Expect(err).NotTo(HaveOccurred())
	Expect(resp.SubmitId).NotTo(BeEmpty())
	return resp.SubmitId
}

// finalResult waits for the one final result of a submit and returns it.
func (h *chatHarness) finalResult(id, submitID string) session.SubmitResultEvent {
	GinkgoHelper()
	Eventually(h.finalResults(id, submitID), "20s", "20ms").Should(HaveLen(1))
	return h.finalResults(id, submitID)()[0]
}

func (h *chatHarness) setChatHold(ch chan struct{}) {
	h.env.chat.mu.Lock()
	h.env.chat.hold = ch
	h.env.chat.mu.Unlock()
}

var _ = Describe("The result of a chat submit", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	It("reports a first submit that opened the pull request", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		submitID := h.submitFor(svc, id)
		res := h.finalResult(id, submitID)
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.Message).To(Equal("Submitted: https://github.com/test/repo/pull/1"))
		Expect(res.PullRequestURL).To(Equal("https://github.com/test/repo/pull/1"))
		Expect(res.PullRequestCreated).To(BeTrue())
		Expect(res.Branch).To(HavePrefix("kvarn"))
		Expect(res.Commit).To(Equal(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+res.Branch)))
		Expect(h.submitResults(id)).To(HaveLen(1), "a delivery that lands at once reports one result")

		Eventually(h.message(id), "10s").Should(Equal(res.Message), "the state message stays as it was")
	})

	It("reports a follow-up commit onto the pull request", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		first := h.finalResult(id, h.submitFor(svc, id))
		h.settlesAs(id, session.StateAwaitingInput)
		h.env.forgeInst.mu.Lock()
		h.env.forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
			Ref: "1", State: "open", HeadBranch: first.Branch, HeadSHA: first.Commit, BaseBranch: "main",
			URL: "https://github.com/test/repo/pull/1",
		}
		h.env.forgeInst.mu.Unlock()

		h.turn(svc, id, "add a farewell")
		var submitID string
		Eventually(func() error {
			resp, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
			if err == nil {
				submitID = resp.SubmitId
			}
			return err
		}, "10s", "50ms").Should(Succeed())
		res := h.finalResult(id, submitID)
		Expect(submitID).NotTo(Equal(first.SubmitID))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.PullRequestCreated).To(BeFalse())
		Expect(res.PullRequestURL).To(Equal("https://github.com/test/repo/pull/1"))
		Expect(res.Branch).To(Equal(first.Branch))
		Expect(gitIn(h.env.bareDir, "rev-parse", res.Commit+"^")).To(Equal(first.Commit))
	})

	It("reports a submit with nothing new", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.finalResult(id, h.submitFor(svc, id))
		h.settlesAs(id, session.StateAwaitingInput)
		Eventually(func() error {
			_, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
			return err
		}, "10s", "50ms").Should(Succeed())

		Eventually(func() []session.SubmitOutcome {
			var out []session.SubmitOutcome
			for _, r := range h.submitResults(id) {
				out = append(out, r.Outcome)
			}
			return out
		}, "20s").Should(Equal([]session.SubmitOutcome{session.SubmitDelivered, session.SubmitNothingNew}))
		res := h.submitResults(id)[1]
		Expect(res.Message).To(Equal("Nothing new to submit"))
		Expect(res.SubmitID).NotTo(BeEmpty())
		Expect(res.PullRequestURL).To(BeEmpty())
	})

	It("reports a submit that the validation stopped", func() {
		h.env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Never\n      run: exit 1\n")
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		res := h.finalResult(id, h.submitFor(svc, id))
		Expect(res.Outcome).To(Equal(session.SubmitStopped))
		Expect(res.Message).To(HavePrefix("Submit stopped: "))
		Expect(h.prCalls()).To(BeZero())
	})

	It("reports a submit that failed before the delivery", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.env.allSandboxes()[0].failExtract.Store(true)
		h.turn(svc, id, "add a farewell")

		res := h.finalResult(id, h.submitFor(svc, id))
		Expect(res.Outcome).To(Equal(session.SubmitFailed))
		Expect(res.Message).To(HavePrefix("Submit failed: the newest work could not be stored"))
	})

	It("reports a submit whose mode delivers nowhere", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		resp, err := svc.StartJob(h.ctx, &v1.StartJobRequest{
			Project: "test-project", Prompt: "how does it work?", Mode: "research", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		id := resp.SessionId
		h.settlesAs(id, session.StateAwaitingInput)

		res := h.finalResult(id, h.submitFor(svc, id))
		Expect(res.Outcome).To(Equal(session.SubmitNothingDelivered))
		Expect(res.Message).To(HavePrefix("Submit delivered nothing"))
	})

	It("reports each scheduled retry before the delivery lands", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(time.Second))
		h.env.forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		before := time.Now()
		submitID := h.submitFor(svc, id)
		res := h.finalResult(id, submitID)
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))

		results := h.submitResults(id)
		Expect(results).To(HaveLen(2))
		retry := results[0]
		Expect(retry.SubmitID).To(Equal(submitID))
		Expect(retry.Outcome).To(Equal(session.SubmitRetryScheduled))
		Expect(retry.Outcome.Final()).To(BeFalse())
		Expect(retry.Message).To(ContainSubstring("retrying"))
		Expect(retry.Attempts).To(Equal(1))
		Expect(retry.NextAttemptAt).To(BeTemporally(">", before))
		Expect(retry.Deadline).To(BeTemporally(">", retry.NextAttemptAt))
		Expect(retry.PullRequestCreated).To(BeTrue(), "the comment failed after the pull request was opened")
		Expect(retry.PullRequestURL).To(Equal(res.PullRequestURL))
		Expect(retry.Commit).To(Equal(res.Commit))
	})

	It("reports a delivery that failed after its push", func() {
		h.env.forgeInst.prErr = &forge.APIError{Op: "create PR", StatusCode: 422, Body: "head branch is protected"}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		res := h.finalResult(id, h.submitFor(svc, id))
		Expect(res.Outcome).To(Equal(session.SubmitDeliveryFailed))
		Expect(res.Message).To(HavePrefix("Delivery failed: "))
		Expect(res.Message).To(ContainSubstring("opens one from a new branch"))
		Expect(res.PullRequestURL).To(BeEmpty())
		Expect(res.PullRequestCreated).To(BeFalse())
		Expect(res.Branch).NotTo(BeEmpty())
		Expect(res.Commit).To(Equal(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+res.Branch)))
	})

	It("reports a submit that the end of the session interrupted", func() {
		h.env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Fixed\n      run: test -f fixed.txt\n")
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.setChatHold(make(chan struct{}))

		submitID := h.submitFor(svc, id)
		Eventually(h.env.chat.running.Load, "20s").Should(BeTrue(), "the fix turn runs")
		_, err := svc.EndSession(h.ctx, &v1.EndSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateCompleted)

		res := h.finalResult(id, submitID)
		Expect(res.Outcome).To(Equal(session.SubmitInterrupted))
		Expect(res.Message).To(ContainSubstring("the session closed"))
		Expect(h.prCalls()).To(BeZero())
	})

	It("reports a submit that the host stopped", func() {
		DeferCleanup(orchestrator.SetShutdownTurnGraceForTest(100 * time.Millisecond))
		h.env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Fixed\n      run: test -f fixed.txt\n")
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.env.agent.ignoreInterrupt.Store(true)
		h.setChatHold(make(chan struct{}))

		submitID := h.submitFor(svc, id)
		Eventually(h.env.chat.running.Load, "20s").Should(BeTrue(), "the fix turn runs")
		stop(svc)

		res := h.finalResult(id, submitID)
		Expect(res.Outcome).To(Equal(session.SubmitInterrupted))
		Expect(res.Message).To(ContainSubstring("the host stopped"))
	})
})

var _ = Describe("The result of a chat submit across a restart", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	It("comes from the next process when the delivery outlives the first", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(2 * time.Second))
		h.env.forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		submitID := h.submitFor(first, id)
		Eventually(func() []session.SubmitResultEvent { return h.submitResults(id) }, "20s").Should(HaveLen(1))
		Expect(h.submitResults(id)[0].Outcome).To(Equal(session.SubmitRetryScheduled))
		stop(first)

		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		res := h.finalResult(id, submitID)
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		Expect(res.PullRequestCreated).To(BeTrue())
	})

	It("reports a stored delivery that cannot be read, without a submit ID", func() {
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		stop(first)
		h.settlesAs(id, session.StateSuspended)
		Expect(h.env.sessionMgr.SaveDelivery(h.ctx, &session.Delivery{
			SessionID: id, Plan: []byte("{not json"), NextAttemptAt: time.Now(), Deadline: time.Now().Add(time.Hour),
		})).To(Succeed())

		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		results := h.submitResults(id)
		Expect(results).To(HaveLen(1))
		Expect(results[0].Outcome).To(Equal(session.SubmitDeliveryFailed))
		Expect(results[0].SubmitID).To(BeEmpty())
		Expect(results[0].Message).To(ContainSubstring("submit again"))
	})

	It("is replayed on the wire from a sequence", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		submitID := h.submitFor(svc, id)
		h.finalResult(id, submitID)

		list, err := h.env.sessionMgr.ListEvents(h.ctx, id, 0, 10000)
		Expect(err).NotTo(HaveOccurred())
		var seq int64
		for _, we := range list {
			if _, ok := we.Event.(session.SubmitResultEvent); ok {
				seq = we.Seq
			}
		}
		Expect(seq).To(BeNumerically(">", 0))

		oc := client.NewOrchestrator(serveOrchestrator(svc), "")
		listed, err := oc.ListSessionEvents(h.ctx, &v1.ListSessionEventsRequest{SessionId: id, AfterSequence: seq - 1})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.Events).NotTo(BeEmpty())
		Expect(listed.Events[0].Sequence).To(Equal(seq))
		wire := listed.Events[0].GetSubmitResult()
		Expect(wire).NotTo(BeNil())
		Expect(wire.SubmitId).To(Equal(submitID))
		Expect(wire.Outcome).To(Equal(v1.SubmitOutcome_SUBMIT_OUTCOME_DELIVERED))
		Expect(wire.Final).To(BeTrue())
		Expect(wire.PullRequestUrl).To(Equal("https://github.com/test/repo/pull/1"))
		Expect(wire.PullRequestCreated).To(BeTrue())
		Expect(wire.Commit).NotTo(BeEmpty())

		// The session is still open, so the watch stays open after the
		// history; the first event is enough.
		stream, err := oc.WatchSession(h.ctx, &v1.WatchSessionRequest{SessionId: id, FromSequence: seq - 1})
		Expect(err).NotTo(HaveOccurred())
		defer stream.Close()
		msg, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			Fail("the stream ended before the submit result")
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(msg.Sequence).To(Equal(seq))
		Expect(msg.GetSubmitResult().GetSubmitId()).To(Equal(submitID))
	})
})
