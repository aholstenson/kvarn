package client

import (
	"bytes"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
)

var _ = Describe("Printer", func() {
	var (
		out, errOut bytes.Buffer
		printer     *Printer
		base        time.Time
	)

	BeforeEach(func() {
		out.Reset()
		errOut.Reset()
		printer = newPrinter(&out, &errOut, time.UTC)
		base = time.Date(2026, 11, 5, 14, 2, 3, 0, time.UTC)
	})

	at := func(offset time.Duration) *timestamppb.Timestamp {
		return timestamppb.New(base.Add(offset))
	}

	It("starts every line with the time the event happened", func() {
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(0),
			Event: &v1.SessionUpdate_AgentTurn{AgentTurn: &v1.AgentTurn{
				Phase: v1.AgentTurnPhase_AGENT_TURN_PHASE_STARTED, Step: 7, Model: "anthropic/claude-sonnet-4-6",
			}},
		})
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(8500 * time.Millisecond),
			Event: &v1.SessionUpdate_AgentTurn{AgentTurn: &v1.AgentTurn{
				Phase: v1.AgentTurnPhase_AGENT_TURN_PHASE_ENDED, Step: 7,
			}},
		})

		Expect(out.String()).To(Equal(
			"14:02:03 [llm] step 7: calling anthropic/claude-sonnet-4-6\n" +
				"14:02:11 [llm] step 7: done after 8.5s\n"))
	})

	It("keeps the columns aligned when an event has no time", func() {
		printer.Print(&v1.SessionUpdate{
			Event: &v1.SessionUpdate_StateChange{StateChange: &v1.StateChange{State: "running", Message: "thinking"}},
		})

		Expect(out.String()).To(Equal("         [running] thinking\n"))
	})

	It("shows a spawn_agent call as the sub-agent and the reason for it", func() {
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(0),
			Event: &v1.SessionUpdate_AgentToolUse{AgentToolUse: &v1.AgentToolUse{
				ToolId:        "spawn_agent",
				ArgumentsJson: `{"name":"explore","description":"Audit commands","prompt":"a very long prompt"}`,
			}},
		})

		Expect(out.String()).To(Equal("14:02:03 => spawn_agent explore \"Audit commands\"\n"))
	})

	It("indents a sub-agent's lines and labels them with its run", func() {
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(0),
			Event: &v1.SessionUpdate_SubAgent{SubAgent: &v1.SubAgent{
				AgentId: "explore#1", Name: "explore", Description: "Audit commands",
				Phase: v1.SubAgentPhase_SUB_AGENT_PHASE_STARTED,
			}},
		})
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(time.Second),
			Event: &v1.SessionUpdate_AgentTurn{AgentTurn: &v1.AgentTurn{
				AgentId: "explore#1", Phase: v1.AgentTurnPhase_AGENT_TURN_PHASE_STARTED, Step: 1,
				Model: "anthropic/claude-haiku-4-5",
			}},
		})
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(4 * time.Second),
			Event: &v1.SessionUpdate_AgentToolUse{AgentToolUse: &v1.AgentToolUse{
				AgentId: "explore#1", ToolId: "read_file", ArgumentsJson: `{"path":"main.go"}`,
			}},
		})
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(252 * time.Second),
			Event: &v1.SessionUpdate_SubAgent{SubAgent: &v1.SubAgent{
				AgentId: "explore#1", Name: "explore",
				Phase: v1.SubAgentPhase_SUB_AGENT_PHASE_FINISHED, Steps: 23, DurationMs: 252000,
			}},
		})

		Expect(out.String()).To(Equal(
			"14:02:03   [explore#1] started: Audit commands\n" +
				"14:02:04   [llm:explore#1] step 1: calling anthropic/claude-haiku-4-5\n" +
				"14:02:07   explore#1 => read_file {\"path\":\"main.go\"}\n" +
				"14:06:15   [explore#1] finished after 4m12s, 23 steps\n"))
	})

	It("reports a failed sub-agent run on stderr with the first line of its error", func() {
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(0),
			Event: &v1.SessionUpdate_SubAgent{SubAgent: &v1.SubAgent{
				AgentId: "plan#2", Name: "plan",
				Phase: v1.SubAgentPhase_SUB_AGENT_PHASE_FINISHED, Steps: 1, DurationMs: 900,
				Error: "sub-agent \"plan\": max steps reached\nmore detail",
			}},
		})

		Expect(out.String()).To(BeEmpty())
		Expect(errOut.String()).To(Equal(
			"14:02:03   [plan#2] failed after 900ms, 1 step: sub-agent \"plan\": max steps reached\n"))
	})

	It("prints the parent's final answer without a time and skips a sub-agent's", func() {
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(0),
			Event:     &v1.SessionUpdate_AgentMessage{AgentMessage: &v1.AgentMessage{AgentId: "explore#1", Text: "findings", Final: true}},
		})
		printer.Print(&v1.SessionUpdate{
			Timestamp: at(0),
			Event:     &v1.SessionUpdate_AgentMessage{AgentMessage: &v1.AgentMessage{Text: "All done.", Final: true}},
		})

		Expect(out.String()).To(Equal("All done.\n"))
	})

	Describe("interactive session events", func() {
		It("prints each line of a user message and its attachments", func() {
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(0),
				Event: &v1.SessionUpdate_UserMessage{UserMessage: &v1.UserMessage{
					Text:        "Use sqlite.\nKeep the API.\n",
					Attachments: []*v1.AttachmentInfo{{Name: "schema.sql", Size: 120}},
				}},
			})

			Expect(out.String()).To(Equal(
				"14:02:03 [user] Use sqlite.\n" +
					"14:02:03 [user] Keep the API.\n" +
					"14:02:03 [user] attached schema.sql (120 bytes)\n"))
		})

		It("prints the agent's question and numbers its choices", func() {
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(0),
				Event: &v1.SessionUpdate_InputRequested{InputRequested: &v1.InputRequested{
					Turn: 2, Question: "Which database?", Choices: []string{"sqlite", "postgres"},
				}},
			})

			Expect(out.String()).To(Equal(
				"14:02:03 [input] the agent asks:\n" +
					"Which database?\n" +
					"  1. sqlite\n" +
					"  2. postgres\n"))
		})

		It("prints how each turn ended, with failures on stderr", func() {
			turn := func(phase v1.TurnPhase, outcome v1.TurnOutcome, err string) {
				printer.Print(&v1.SessionUpdate{
					Timestamp: at(0),
					Event: &v1.SessionUpdate_Turn{Turn: &v1.Turn{
						Phase: phase, Turn: 3, Outcome: outcome, Error: err,
					}},
				})
			}
			turn(v1.TurnPhase_TURN_PHASE_STARTED, 0, "")
			turn(v1.TurnPhase_TURN_PHASE_ENDED, v1.TurnOutcome_TURN_OUTCOME_REPLY, "")
			turn(v1.TurnPhase_TURN_PHASE_ENDED, v1.TurnOutcome_TURN_OUTCOME_INPUT_REQUESTED, "")
			turn(v1.TurnPhase_TURN_PHASE_ENDED, v1.TurnOutcome_TURN_OUTCOME_INTERRUPTED, "orchestrator restarted")
			turn(v1.TurnPhase_TURN_PHASE_ENDED, v1.TurnOutcome_TURN_OUTCOME_FAILED, "model error\nbody")
			turn(v1.TurnPhase_TURN_PHASE_ENDED, v1.TurnOutcome_TURN_OUTCOME_BUDGET_REACHED, "")

			Expect(out.String()).To(Equal(
				"14:02:03 [turn 3] started\n" +
					"14:02:03 [turn 3] ended, waiting for a message\n" +
					"14:02:03 [turn 3] ended, waiting for an answer\n"))
			Expect(errOut.String()).To(Equal(
				"14:02:03 [turn 3] interrupted: orchestrator restarted\n" +
					"14:02:03 [turn 3] failed: model error\n" +
					"14:02:03 [turn 3] stopped at its budget\n"))
		})

		It("prints budget events and says how to go on after a spent budget", func() {
			budget := func(b *v1.BudgetEvent) {
				printer.Print(&v1.SessionUpdate{Timestamp: at(0), Event: &v1.SessionUpdate_Budget{Budget: b}})
			}
			budget(&v1.BudgetEvent{
				Kind: v1.BudgetEventKind_BUDGET_EVENT_KIND_TURN_CAP_REACHED,
				Turn: 3, TurnSpentUsd: 5.25, TurnLimitUsd: 5, SpentUsd: 9, LimitUsd: 20, CeilingUsd: 80,
			})
			budget(&v1.BudgetEvent{
				Kind: v1.BudgetEventKind_BUDGET_EVENT_KIND_REACHED, SpentUsd: 20, LimitUsd: 20, CeilingUsd: 80,
			})
			budget(&v1.BudgetEvent{
				Kind: v1.BudgetEventKind_BUDGET_EVENT_KIND_RAISED, SpentUsd: 20, LimitUsd: 80,
				PreviousLimitUsd: 20, CeilingUsd: 80,
			})
			budget(&v1.BudgetEvent{
				Kind: v1.BudgetEventKind_BUDGET_EVENT_KIND_REACHED, SpentUsd: 80.5, LimitUsd: 80, CeilingUsd: 80,
			})

			Expect(out.String()).To(Equal(
				"14:02:03 [budget] raised from $20.00 to $80.00 (ceiling $80.00), $20.00 spent\n"))
			Expect(errOut.String()).To(Equal(
				"14:02:03 [budget] turn 3 reached the turn cap: $5.25 of $5.00; the next message starts a new turn\n" +
					"14:02:03 [budget] reached: $20.00 of $20.00 spent; raise it with /budget or 'kvarn chat budget', up to $80.00\n" +
					"14:02:03 [budget] reached: $80.50 of $80.00 spent; it is at its ceiling of $80.00; submit or end the session\n"))
		})

		It("prints how a suspend and a resume were done", func() {
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(0),
				Event: &v1.SessionUpdate_Lifecycle{Lifecycle: &v1.SessionLifecycle{
					Phase:      v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_SUSPENDED,
					Method:     v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_MEMORY_SNAPSHOT,
					DurationMs: 2340, Reason: "idle",
				}},
			})
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(time.Minute),
				Event: &v1.SessionUpdate_Lifecycle{Lifecycle: &v1.SessionLifecycle{
					Phase:      v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_RESUMED,
					Method:     v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_CHECKPOINT,
					DurationMs: 9000, Error: "snapshot missing",
				}},
			})

			Expect(out.String()).To(Equal(
				"14:02:03 [vm] suspended (memory snapshot) in 2.3s, idle\n" +
					"14:03:03 [vm] resumed (cold boot from checkpoint) in 9s\n"))
			Expect(errOut.String()).To(Equal("14:03:03 [vm] memory snapshot not used: snapshot missing\n"))
		})

		It("prints how long a boot took and its longer phases", func() {
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(0),
				Event: &v1.SessionUpdate_BootTiming{BootTiming: &v1.BootTiming{
					Kind:    v1.BootKind_BOOT_KIND_START,
					TotalMs: 41300,
					Phases: []*v1.BootPhase{
						{Name: "clone", DurationMs: 1800},
						{Name: "guest_config", DurationMs: 30},
						{Name: "vm_create", DurationMs: 9100},
						{Name: "dependencies", DurationMs: 25200},
					},
				}},
			})
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(time.Minute),
				Event: &v1.SessionUpdate_BootTiming{BootTiming: &v1.BootTiming{
					Kind:    v1.BootKind_BOOT_KIND_SNAPSHOT_RESUME,
					TotalMs: 2400,
					Phases:  []*v1.BootPhase{{Name: "snapshot_restore", DurationMs: 1900}},
				}},
			})

			Expect(out.String()).To(Equal(
				"14:02:03 [boot] booted in 41s (clone 1.8s, vm_create 9.1s, dependencies 25s)\n" +
					"14:03:03 [boot] resumed from snapshot in 2.4s (snapshot_restore 1.9s)\n"))
		})

		It("prints a checkpoint with a short commit", func() {
			printer.Print(&v1.SessionUpdate{
				Timestamp: at(0),
				Event: &v1.SessionUpdate_Checkpoint{Checkpoint: &v1.Checkpoint{
					Turn: 2, Commit: "0123456789abcdef0123", ChangedFiles: 1,
				}},
			})

			Expect(out.String()).To(Equal("14:02:03 [checkpoint] 0123456789ab, 1 file changed\n"))
		})
	})
})
