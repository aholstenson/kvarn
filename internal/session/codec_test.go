package session

import (
	"encoding/json"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("agent_turn payload codec", func() {
	It("round-trips a started turn as a durable event", func() {
		kind, payload, durable, err := encodeEvent(AgentTurnEvent{
			SessionID: "s1",
			Phase:     AgentTurnStarted,
			Step:      7,
			Model:     "anthropic/claude-sonnet-4-6",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(kind).To(Equal(kindAgentTurn))
		Expect(durable).To(BeTrue())

		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(AgentTurnEvent{
			SessionID: "s1",
			Phase:     AgentTurnStarted,
			Step:      7,
			Model:     "anthropic/claude-sonnet-4-6",
		}))
	})

	It("round-trips an ended turn with its agent and final flag", func() {
		kind, payload, durable, err := encodeEvent(AgentTurnEvent{
			SessionID: "s1",
			AgentID:   "plan/ab12",
			Phase:     AgentTurnEnded,
			Step:      2,
			Final:     true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(durable).To(BeTrue())

		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(AgentTurnEvent{
			SessionID: "s1",
			AgentID:   "plan/ab12",
			Phase:     AgentTurnEnded,
			Step:      2,
			Final:     true,
		}))
	})

	It("keeps the responding phase out of the durable log", func() {
		_, _, durable, err := encodeEvent(AgentTurnEvent{
			SessionID: "s1",
			Phase:     AgentTurnResponding,
			Step:      7,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(durable).To(BeFalse())
	})
})

var _ = Describe("agent_retry payload codec", func() {
	It("round-trips an attempt including its delay in milliseconds", func() {
		kind, payload, durable, err := encodeEvent(AgentRetryEvent{
			SessionID:   "s1",
			Step:        3,
			Attempt:     2,
			MaxAttempts: 10,
			Delay:       1500 * time.Millisecond,
			StatusCode:  503,
			Provider:    "anthropic",
			Model:       "claude-sonnet-4-6",
			Error:       "overloaded",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(kind).To(Equal(kindAgentRetry))
		Expect(durable).To(BeTrue())

		var raw map[string]any
		Expect(json.Unmarshal(payload, &raw)).To(Succeed())
		Expect(raw).To(HaveKeyWithValue("delay_ms", float64(1500)))

		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(AgentRetryEvent{
			SessionID:   "s1",
			Step:        3,
			Attempt:     2,
			MaxAttempts: 10,
			Delay:       1500 * time.Millisecond,
			StatusCode:  503,
			Provider:    "anthropic",
			Model:       "claude-sonnet-4-6",
			Error:       "overloaded",
		}))
	})

	It("trims an error too large for the payload cap", func() {
		_, payload, _, err := encodeEvent(AgentRetryEvent{
			SessionID: "s1",
			Error:     strings.Repeat("x", payloadCap*2),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(len(payload)).To(BeNumerically("<=", payloadCap))

		ev, err := decodeEvent(kindAgentRetry, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev.(AgentRetryEvent).Error).To(HaveSuffix(truncationMarker))
	})
})

var _ = Describe("sub_agent payload codec", func() {
	It("round-trips a finished run including its duration in milliseconds", func() {
		in := SubAgentEvent{
			SessionID:   "s1",
			AgentID:     "explore#2",
			Name:        "explore",
			Description: "Audit the change",
			Phase:       SubAgentFinished,
			Model:       "anthropic/claude-haiku-4-5",
			Steps:       41,
			Duration:    7*time.Minute + 37*time.Second,
			Error:       "max steps reached",
		}
		kind, payload, durable, err := encodeEvent(in)
		Expect(err).NotTo(HaveOccurred())
		Expect(kind).To(Equal(kindSubAgent))
		Expect(durable).To(BeTrue())

		var raw map[string]any
		Expect(json.Unmarshal(payload, &raw)).To(Succeed())
		Expect(raw).To(HaveKeyWithValue("duration_ms", float64(457000)))

		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(in))
	})

	It("trims an error too large for the payload cap", func() {
		_, payload, _, err := encodeEvent(SubAgentEvent{
			SessionID: "s1",
			AgentID:   "explore#1",
			Phase:     SubAgentFinished,
			Error:     strings.Repeat("x", payloadCap*2),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(len(payload)).To(BeNumerically("<=", payloadCap))

		ev, err := decodeEvent(kindSubAgent, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev.(SubAgentEvent).Error).To(HaveSuffix(truncationMarker))
	})
})

var _ = Describe("pull_request payload codec", func() {
	It("encodes the ref as a string and never writes a number", func() {
		kind, payload, durable, err := encodeEvent(PullRequestEvent{
			SessionID: "s1",
			URL:       "https://example.com/pr/42",
			Ref:       "42",
			Branch:    "kvarn/thing",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(durable).To(BeTrue())
		Expect(kind).To(Equal(kindPullRequest))

		var raw map[string]any
		Expect(json.Unmarshal(payload, &raw)).To(Succeed())
		Expect(raw).To(HaveKeyWithValue("ref", "42"))
		Expect(raw).NotTo(HaveKey("number"))
	})

	It("decodes a row written with the string ref", func() {
		payload := []byte(`{"session_id":"s1","url":"https://example.com/pr/42","ref":"42","branch":"kvarn/thing"}`)
		ev, err := decodeEvent(kindPullRequest, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(PullRequestEvent{
			SessionID: "s1",
			URL:       "https://example.com/pr/42",
			Ref:       "42",
			Branch:    "kvarn/thing",
		}))
	})

	It("decodes a legacy row that carries a numeric number", func() {
		payload := []byte(`{"session_id":"s1","url":"https://example.com/pr/42","number":42,"branch":"kvarn/thing"}`)
		ev, err := decodeEvent(kindPullRequest, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(PullRequestEvent{
			SessionID: "s1",
			URL:       "https://example.com/pr/42",
			Ref:       "42",
			Branch:    "kvarn/thing",
		}))
	})

	It("re-encodes a decoded legacy row as a string ref", func() {
		ev, err := decodeEvent(kindPullRequest, []byte(`{"session_id":"s1","number":7}`))
		Expect(err).NotTo(HaveOccurred())

		_, payload, _, err := encodeEvent(ev)
		Expect(err).NotTo(HaveOccurred())
		var raw map[string]any
		Expect(json.Unmarshal(payload, &raw)).To(Succeed())
		Expect(raw).To(HaveKeyWithValue("ref", "7"))
		Expect(raw).NotTo(HaveKey("number"))
	})
})

var _ = Describe("interactive session payload codecs", func() {
	DescribeTable("round-trips each interactive event as a durable event",
		func(in Event, wantKind string) {
			kind, payload, durable, err := encodeEvent(in)
			Expect(err).NotTo(HaveOccurred())
			Expect(durable).To(BeTrue())
			Expect(kind).To(Equal(wantKind))

			ev, err := decodeEvent(kind, payload)
			Expect(err).NotTo(HaveOccurred())
			Expect(ev).To(Equal(in))
		},
		Entry("user_message", UserMessageEvent{
			SessionID: "s1",
			Text:      "Use the blue button instead.",
			Attachments: []Attachment{{
				Name: "mock.png", MediaType: "image/png", Size: 12, SHA256: "abc",
			}},
			KeyID:          "key-1",
			IdempotencyKey: "msg-1",
		}, kindUserMessage),
		Entry("input_requested", InputRequestedEvent{
			SessionID: "s1",
			Turn:      2,
			Question:  "Which database?",
			Choices:   []string{"sqlite", "postgres"},
		}, kindInputRequested),
		Entry("turn started", TurnEvent{SessionID: "s1", Phase: TurnStarted, Turn: 3}, kindTurn),
		Entry("turn ended", TurnEvent{
			SessionID: "s1", Phase: TurnEnded, Turn: 3,
			Outcome: TurnOutcomeFailed, Error: "model refused",
		}, kindTurn),
		Entry("lifecycle", LifecycleEvent{
			SessionID: "s1",
			Phase:     LifecycleResumed,
			Method:    LifecycleCheckpoint,
			Duration:  2500 * time.Millisecond,
			Reason:    "message",
			Error:     "snapshot missing",
		}, kindLifecycle),
		Entry("checkpoint", CheckpointEvent{
			SessionID: "s1", Turn: 4, Commit: "0123abcd", ChangedFiles: 7,
		}, kindCheckpoint),
		Entry("budget reached", BudgetEvent{
			SessionID: "s1", Kind: BudgetReached, SpentUSD: 20.01, LimitUSD: 20, CeilingUSD: 80, Turn: 6,
		}, kindBudget),
		Entry("budget raised", BudgetEvent{
			SessionID: "s1", Kind: BudgetRaised, SpentUSD: 20.01, LimitUSD: 40, PreviousLimitUSD: 20,
			CeilingUSD: 80, KeyID: "key-1",
		}, kindBudget),
		Entry("preview ready", PreviewEvent{
			SessionID: "s1", State: PreviewReady,
			Sites: []PreviewSite{{Name: "web", URL: "https://web-ab12cd34.example.com"}},
		}, kindPreview),
		Entry("preview failed", PreviewEvent{
			SessionID: "s1", State: PreviewFailed, Error: "ready check \"web\" never passed",
		}, kindPreview),
		Entry("turn cap reached", BudgetEvent{
			SessionID: "s1", Kind: BudgetTurnCapReached, SpentUSD: 12, LimitUSD: 20, CeilingUSD: 80,
			TurnSpentUSD: 5.2, TurnLimitUSD: 5, Turn: 3,
		}, kindBudget),
	)

	It("keeps attachment content out of a user message payload", func() {
		_, payload, _, err := encodeEvent(UserMessageEvent{
			SessionID:   "s1",
			Text:        "see file",
			Attachments: []Attachment{{Name: "a.txt", SHA256: "abc", Data: []byte("secret bytes")}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(payload)).NotTo(ContainSubstring("secret bytes"))
	})

	It("trims a user message too large for the payload cap", func() {
		_, payload, _, err := encodeEvent(UserMessageEvent{
			SessionID: "s1",
			Text:      strings.Repeat("x", payloadCap*2),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(len(payload)).To(BeNumerically("<=", payloadCap))

		var raw map[string]any
		Expect(json.Unmarshal(payload, &raw)).To(Succeed())
		Expect(raw).To(HaveKeyWithValue("truncated", true))

		ev, err := decodeEvent(kindUserMessage, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev.(UserMessageEvent).Text).To(HaveSuffix(truncationMarker))
	})

	It("trims a question too large for the payload cap and keeps its choices", func() {
		_, payload, _, err := encodeEvent(InputRequestedEvent{
			SessionID: "s1",
			Question:  strings.Repeat("q", payloadCap*2),
			Choices:   []string{"yes", "no"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(len(payload)).To(BeNumerically("<=", payloadCap))

		ev, err := decodeEvent(kindInputRequested, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev.(InputRequestedEvent).Question).To(HaveSuffix(truncationMarker))
		Expect(ev.(InputRequestedEvent).Choices).To(Equal([]string{"yes", "no"}))
	})

	Describe("InterruptedTurn", func() {
		encodeTurn := func(e TurnEvent) []byte {
			_, payload, _, err := encodeEvent(e)
			Expect(err).NotTo(HaveOccurred())
			return payload
		}

		It("closes a turn that started and never ended", func() {
			kind, payload, ok, err := InterruptedTurn("s1",
				encodeTurn(TurnEvent{SessionID: "s1", Phase: TurnStarted, Turn: 5}), "restarted")
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
			Expect(kind).To(Equal(TurnEventKind))

			ev, err := decodeEvent(kind, payload)
			Expect(err).NotTo(HaveOccurred())
			Expect(ev).To(Equal(TurnEvent{
				SessionID: "s1", Phase: TurnEnded, Turn: 5,
				Outcome: TurnOutcomeInterrupted, Error: "restarted",
			}))
		})

		It("reports nothing for a turn that ended", func() {
			_, _, ok, err := InterruptedTurn("s1",
				encodeTurn(TurnEvent{SessionID: "s1", Phase: TurnEnded, Turn: 5, Outcome: TurnOutcomeReply}), "x")
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeFalse())
		})

		It("reports nothing for a session with no turn", func() {
			_, _, ok, err := InterruptedTurn("s1", nil, "x")
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeFalse())
		})
	})
})
