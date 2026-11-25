package orchestrator_test

import (
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"

	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("Messages across a restart", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
		DeferCleanup(orchestrator.SetShutdownTurnGraceForTest(100 * time.Millisecond))
	})

	texts := func() []string {
		var out []string
		for _, m := range h.env.chat.received() {
			out = append(out, m.Text)
		}
		return out
	}
	hold := func(ch chan struct{}) {
		h.env.chat.mu.Lock()
		h.env.chat.hold = ch
		h.env.chat.mu.Unlock()
	}

	It("runs a message that waited in the mailbox when the process stopped", func() {
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		h.env.agent.ignoreInterrupt.Store(true)
		h.env.agent.refuseEnqueue.Store(true)
		hold(make(chan struct{}))
		h.send(first, id, "add a farewell")
		h.settlesAs(id, session.StateRunning)
		Eventually(h.env.chat.running.Load, "10s").Should(BeTrue())
		h.send(first, id, "and a toast")
		stop(first)
		Expect(texts()).NotTo(ContainElement("and a toast"))

		h.env.agent.ignoreInterrupt.Store(false)
		h.env.agent.refuseEnqueue.Store(false)
		hold(nil)
		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Eventually(texts, "20s").Should(ContainElement("and a toast"))
		h.settlesAs(id, session.StateAwaitingInput)
		Expect(texts()).To(HaveLen(3), "the message the agent had is not run again")
	})

	It("runs the job prompt when the process stopped before the first turn was stored", func() {
		h.env.provider.unsupported = true
		h.env.agent.ignoreInterrupt.Store(true)
		hold(make(chan struct{}))
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.start(first)
		Eventually(h.env.chat.running.Load, "10s").Should(BeTrue())
		h.env.allSandboxes()[0].failExtract.Store(true)
		stop(first)
		_, err := h.env.sessionMgr.GetTranscript(h.ctx, id)
		Expect(err).To(MatchError(session.ErrTranscriptNotFound))

		h.env.agent.ignoreInterrupt.Store(false)
		hold(nil)
		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Eventually(h.turnsEnded(id), "20s").Should(BeNumerically(">=", 2))
		h.settlesAs(id, session.StateAwaitingInput)
		received := h.env.chat.received()
		Expect(received).To(HaveLen(2))
		Expect(received[1].Text).To(ContainSubstring("add a greeting"))
		ended := h.turns(id, session.TurnEnded)
		Expect(ended[len(ended)-1].Outcome).To(Equal(session.TurnOutcomeReply))
	})

	It("does not run a message again that the agent had", func() {
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		h.turn(first, id, "add a farewell")
		stop(first)
		h.settlesAs(id, session.StateSuspended)

		second := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Consistently(h.state(id), "500ms").Should(Equal(session.StateSuspended))
		h.turn(second, id, "and a toast")
		Expect(texts()).To(Equal([]string{h.env.chat.received()[0].Text, "add a farewell", "and a toast"}))
	})
})

var _ = Describe("Chats on a draining host", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	texts := func() []string {
		var out []string
		for _, m := range h.env.chat.received() {
			out = append(out, m.Text)
		}
		return out
	}
	suspendedChat := func(svc *orchestrator.Service) string {
		GinkgoHelper()
		id := h.startIdle(svc)
		_, err := svc.SuspendSession(h.ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateSuspended)
		return id
	}
	drain := func(svc *orchestrator.Service, on bool) {
		GinkgoHelper()
		_, err := svc.SetDrain(h.ctx, &v1.SetDrainRequest{Draining: on, Reason: "upgrade"})
		Expect(err).NotTo(HaveOccurred())
	}

	It("refuses a resume, keeps a message and runs it when the drain ends", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := suspendedChat(svc)
		drain(svc, true)

		_, err := svc.ResumeSession(h.ctx, &v1.ResumeSessionRequest{SessionId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		Expect(err.Error()).To(ContainSubstring("draining"))
		_, err = svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))

		resp := h.send(svc, id, "add a farewell")
		Expect(resp.Queued).To(BeTrue())
		Eventually(h.message(id), "10s").Should(ContainSubstring("draining"))
		Consistently(h.state(id), "500ms").Should(Equal(session.StateSuspended))
		Expect(texts()).NotTo(ContainElement("add a farewell"))

		drain(svc, false)
		Eventually(texts, "20s").Should(ContainElement("add a farewell"))
		h.settlesAs(id, session.StateAwaitingInput)
	})

	It("runs a message sent during a drain after a restart", func() {
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := suspendedChat(first)
		drain(first, true)
		h.send(first, id, "add a farewell")
		Eventually(h.message(id), "10s").Should(ContainSubstring("draining"))
		stop(first)

		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Eventually(texts, "20s").Should(ContainElement("add a farewell"))
		h.settlesAs(id, session.StateAwaitingInput)
	})
})
