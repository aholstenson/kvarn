package orchestrator_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
