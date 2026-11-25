package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/attachment"
)

// turnStep is one model step of a turnSession. It may change the session's
// transcript the way a real step does, and returns the text the model wrote,
// whether the session is done, and an error.
type turnStep func(ctx context.Context, s *turnSession) (text string, done bool, err error)

// turnSession plays back steps from a script that all sessions of a
// conversation share, so a turn that moves to a new session keeps going
// through the same script.
type turnSession struct {
	seed      []*llms.Message
	msgs      []*llms.Message
	injected  []*llms.Message
	script    *[]turnStep
	completed int
	result    llms.Result
	resultErr error
}

func (s *turnSession) Step(ctx context.Context) (llms.StepInfo, bool, error) {
	Expect(*s.script).NotTo(BeEmpty(), "Step was called more often than the script allows")
	step := (*s.script)[0]
	*s.script = (*s.script)[1:]
	text, done, err := step(ctx, s)
	if err != nil {
		return llms.StepInfo{Step: s.completed}, done, err
	}
	s.completed++
	if done && s.result == nil && s.resultErr == nil {
		s.result = llms.TextResult{Text: text}
	}
	return llms.StepInfo{Step: s.completed, Output: llms.TurnOutput{Text: text}}, done, nil
}

func (s *turnSession) Result() (llms.Result, error) {
	if s.resultErr != nil {
		return nil, s.resultErr
	}
	return s.result, nil
}

func (s *turnSession) Messages() []*llms.Message { return slices.Clone(s.msgs) }

func (s *turnSession) Inject(msgs ...*llms.Message) {
	s.injected = append(s.injected, msgs...)
	s.msgs = append(s.msgs, msgs...)
}

func (s *turnSession) add(m *llms.Message) { s.msgs = append(s.msgs, m) }

// say is a step where the model answers and ends the turn.
func say(text string) turnStep {
	return func(_ context.Context, s *turnSession) (string, bool, error) {
		s.add(llms.NewMessage(llms.RoleAssistant, llms.NewTextPart(text)))
		return text, true, nil
	}
}

// toolStep is a step where the model calls a tool that run executes.
func toolStep(id, name string, run func(ctx context.Context) llms.MessagePart) turnStep {
	return func(ctx context.Context, s *turnSession) (string, bool, error) {
		s.add(llms.NewMessage(llms.RoleAssistant, llms.NewToolCallPart(id, name, "{}")))
		s.add(llms.NewMessage(llms.RoleUser, run(ctx)))
		return "", false, nil
	}
}

func textOf(m *llms.Message) string {
	var sb strings.Builder
	for _, p := range m.Parts {
		if t, ok := p.(*llms.TextPart); ok {
			sb.WriteString(t.Text)
		}
	}
	return sb.String()
}

// expectValid checks that every tool call in msgs has a result in the next
// message.
func expectValid(msgs []*llms.Message) {
	for i, m := range msgs {
		calls := toolCallParts(m)
		if len(calls) == 0 {
			continue
		}
		Expect(i+1).To(BeNumerically("<", len(msgs)), "a tool call ends the transcript")
		ids := map[string]bool{}
		for _, p := range msgs[i+1].Parts {
			if r, ok := p.(*llms.ToolResultPart); ok {
				ids[r.ID] = true
			}
		}
		for _, c := range calls {
			Expect(ids).To(HaveKey(c.ID), "tool call %s has no result", c.ID)
		}
	}
}

// newInteractiveConversation builds an interactive conversation on scripted
// sessions, the way open would on real ones.
func newInteractiveConversation(script *[]turnStep, sessions *[]*turnSession) *codingConversation {
	c := &codingConversation{
		agentCtx:    &agent.Context{Prompt: "the first task"},
		mode:        ModeInteractive,
		textBufs:    make(map[string]*strings.Builder),
		turns:       make(map[string]*turnState),
		subModels:   make(map[string]string),
		toolkit:     &CodingToolkit{ask: &askState{}, tasks: NewTaskList(), merge: &mergeState{}},
		interactive: &interactiveState{},
	}
	c.start = func(_ context.Context, msgs ...*llms.Message) (agentSession, error) {
		s := &turnSession{seed: slices.Clone(msgs), msgs: slices.Clone(msgs), script: script}
		*sessions = append(*sessions, s)
		return s, nil
	}
	return c
}

var _ = Describe("interactive conversation", func() {
	var (
		conv     *codingConversation
		script   []turnStep
		sessions []*turnSession
		ctx      context.Context
	)

	BeforeEach(func() {
		script = nil
		sessions = nil
		ctx = context.Background()
		conv = newInteractiveConversation(&script, &sessions)
	})

	ask := func(question string, choices ...string) turnStep {
		return toolStep("ask-1", "ask_user", func(ctx context.Context) llms.MessagePart {
			out, err := (&askUserTool{state: conv.toolkit.ask}).Execute(ctx, &AskUserInput{Question: question, Choices: choices})
			Expect(err).NotTo(HaveOccurred())
			return llms.NewToolResultPart("ask-1", "ask_user", out.Message, "")
		})
	}

	It("ends the turn with the question when the agent calls ask_user", func() {
		script = []turnStep{
			ask("Which database?", "sqlite", " postgres ", ""),
			func(context.Context, *turnSession) (string, bool, error) {
				Fail("the turn went on after ask_user")
				return "", false, nil
			},
		}

		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "add storage"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeInputRequested))
		Expect(res.Question).To(Equal(&agent.Question{Text: "Which database?", Choices: []string{"sqlite", "postgres"}}))
		Expect(res.Steps).To(Equal(1))
		expectValid(conv.transcript())

		// The answer starts the next turn, which sees the question and its
		// result before the answer.
		script = []turnStep{say("Using postgres.")}
		res, err = conv.RunTurn(ctx, agent.UserMessage{Text: "postgres"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		Expect(res.Text).To(Equal("Using postgres."))
		seed := sessions[len(sessions)-1].seed
		Expect(seed).To(HaveLen(4))
		Expect(textOf(seed[0])).To(Equal("add storage"))
		Expect(seed[2].Parts[0]).To(BeAssignableToTypeOf(&llms.ToolResultPart{}))
		Expect(textOf(seed[3])).To(Equal("postgres"))
	})

	It("refuses a second question in the same step", func() {
		tool := &askUserTool{state: conv.toolkit.ask}
		_, err := tool.Execute(ctx, &AskUserInput{Question: "one?"})
		Expect(err).NotTo(HaveOccurred())
		_, err = tool.Execute(ctx, &AskUserInput{Question: "two?"})
		Expect(err).To(MatchError(ContainSubstring("one question at a time")))
		_, err = (&askUserTool{state: &askState{}}).Execute(ctx, &AskUserInput{Question: "  "})
		Expect(err).To(HaveOccurred())
	})

	It("injects a message that arrives during the turn before the next step", func() {
		script = []turnStep{
			toolStep("call-1", "list_files", func(context.Context) llms.MessagePart {
				Expect(conv.Enqueue(agent.UserMessage{Text: "also update the docs"})).To(BeTrue())
				return llms.NewToolResultPart("call-1", "list_files", "a.go", "")
			}),
			func(_ context.Context, s *turnSession) (string, bool, error) {
				Expect(s.injected).To(HaveLen(1))
				Expect(textOf(s.injected[0])).To(Equal("also update the docs"))
				return say("Done, docs too.")(ctx, s)
			},
		}

		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "rename the flag"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		Expect(res.Text).To(Equal("Done, docs too."))
		Expect(conv.checkTask()).To(And(ContainSubstring("rename the flag"), ContainSubstring("also update the docs")))
	})

	It("keeps the turn going when a message arrives as the agent finishes", func() {
		script = []turnStep{
			func(_ context.Context, s *turnSession) (string, bool, error) {
				Expect(conv.Enqueue(agent.UserMessage{Text: "wait, one more thing"})).To(BeTrue())
				return say("All done.")(ctx, s)
			},
			say("Handled the extra thing."),
		}

		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "do it"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Text).To(Equal("Handled the extra thing."))
		Expect(res.Steps).To(Equal(2))
		Expect(sessions).To(HaveLen(2), "a finished session makes no more calls, so the turn moves to a new one")
		Expect(textOf(sessions[1].injected[0])).To(Equal("wait, one more thing"))
	})

	It("accepts no message and no interrupt while no turn runs", func() {
		Expect(conv.Enqueue(agent.UserMessage{Text: "hello"})).To(BeFalse())
		Expect(conv.Interrupt()).To(BeFalse())
	})

	It("refuses a second turn while one runs", func() {
		started := make(chan struct{})
		release := make(chan struct{})
		script = []turnStep{func(_ context.Context, s *turnSession) (string, bool, error) {
			close(started)
			<-release
			return say("ok")(ctx, s)
		}}
		done := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "first"})
			done <- err
		}()
		<-started
		_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "second"})
		Expect(err).To(MatchError(agent.ErrTurnRunning))
		close(release)
		Expect(<-done).NotTo(HaveOccurred())
	})

	Describe("interrupt", func() {
		// runInterrupted runs a turn whose first step waits for its context
		// to end, and interrupts it while it waits.
		runInterrupted := func(step turnStep) *agent.TurnResult {
			waiting := make(chan struct{})
			script = []turnStep{func(ctx context.Context, s *turnSession) (string, bool, error) {
				close(waiting)
				return step(ctx, s)
			}}
			go func() {
				<-waiting
				Expect(conv.Interrupt()).To(BeTrue())
			}()
			res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "run the tests"})
			Expect(err).NotTo(HaveOccurred())
			return res
		}

		It("gives a tool call that was running a result, so the transcript stays valid", func() {
			res := runInterrupted(func(ctx context.Context, s *turnSession) (string, bool, error) {
				s.add(llms.NewMessage(llms.RoleAssistant,
					llms.NewTextPart("Running them."),
					llms.NewToolCallPart("exec-1", "exec_command", `{"command":"go test ./..."}`)))
				<-ctx.Done()
				return "", true, ctx.Err()
			})
			Expect(res.Outcome).To(Equal(agent.OutcomeInterrupted))

			msgs := conv.transcript()
			expectValid(msgs)
			last := msgs[len(msgs)-1]
			Expect(last.Role).To(Equal(llms.RoleUser))
			Expect(last.Parts[0]).To(Equal(&llms.ToolResultPart{ID: "exec-1", Name: "exec_command", Error: interruptedToolResult}))
		})

		It("stops a model call and tells the next turn about the interruption", func() {
			res := runInterrupted(func(ctx context.Context, _ *turnSession) (string, bool, error) {
				<-ctx.Done()
				return "", true, ctx.Err()
			})
			Expect(res.Outcome).To(Equal(agent.OutcomeInterrupted))

			script = []turnStep{say("Checked the workspace; continuing.")}
			_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "go on"})
			Expect(err).NotTo(HaveOccurred())
			seed := sessions[len(sessions)-1].seed
			Expect(textOf(seed[len(seed)-1])).To(Equal(interruptedNotice + "\n\ngo on"))
		})

		It("keeps a message that was queued but never delivered", func() {
			res := runInterrupted(func(ctx context.Context, _ *turnSession) (string, bool, error) {
				Expect(conv.Enqueue(agent.UserMessage{Text: "use the race detector"})).To(BeTrue())
				<-ctx.Done()
				return "", true, ctx.Err()
			})
			Expect(res.Outcome).To(Equal(agent.OutcomeInterrupted))
			msgs := conv.transcript()
			Expect(textOf(msgs[len(msgs)-1])).To(Equal("use the race detector"))
		})
	})

	It("stays usable after a turn fails", func() {
		script = []turnStep{func(context.Context, *turnSession) (string, bool, error) {
			return "", true, errors.New("provider exploded")
		}}
		_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "first"})
		Expect(err).To(MatchError("provider exploded"))

		script = []turnStep{say("ok")}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "again"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		seed := sessions[len(sessions)-1].seed
		Expect(textOf(seed[0])).To(Equal("first"), "the failed turn's message stays in the transcript")
		Expect(textOf(seed[len(seed)-1])).To(HavePrefix(failedNotice))
	})

	It("reports a turn that used its step budget", func() {
		script = []turnStep{func(_ context.Context, s *turnSession) (string, bool, error) {
			s.resultErr = &llms.MaxStepsError{}
			return "half way", true, nil
		}}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "big job"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeStepLimit))
		Expect(res.Text).To(Equal("half way"))
	})

	It("serves Run as a turn, with the context's task on the first call", func() {
		script = []turnStep{ask("Which one?", "a", "b")}
		text, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal("Which one?\n- a\n- b"))
		Expect(textOf(sessions[0].seed[0])).To(Equal("the first task"))
		_, err = conv.Run(ctx, "")
		Expect(err).To(HaveOccurred())
	})

	Describe("state", func() {
		image := []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 255}

		It("restores a conversation that continues with the next turn", func() {
			script = []turnStep{
				toolStep("view-1", "view_file", func(context.Context) llms.MessagePart {
					conv.toolkit.tasks.Add("write the migration")
					conv.toolkit.tasks.Add("update docs")
					part := llms.NewToolResultPart("view-1", "view_file", "the screenshot", "")
					part.Attachments = []llms.MessagePart{llms.NewBinaryPart("image/png", image).WithName("shot.png")}
					return part
				}),
				say("Looked at it."),
			}
			_, err := conv.RunTurn(ctx, agent.UserMessage{
				Text:        "look at the attached spec",
				Attachments: []attachment.File{{Name: "spec.pdf", MediaType: "application/pdf", Data: []byte("%PDF-1.7 \x00\xff")}},
			})
			Expect(err).NotTo(HaveOccurred())
			conv.validator.set("check\x00prompt", []string{"missing test"})

			data, err := conv.ExportState()
			Expect(err).NotTo(HaveOccurred())
			var raw map[string]any
			Expect(json.Unmarshal(data, &raw)).To(Succeed())
			Expect(raw["version"]).To(BeEquivalentTo(1))
			Expect(raw["mode"]).To(Equal("interactive"))

			var script2 []turnStep
			var sessions2 []*turnSession
			restored := newInteractiveConversation(&script2, &sessions2)
			state, err := decodeState(data)
			Expect(err).NotTo(HaveOccurred())
			restored.applyState(state)

			Expect(restored.transcript()).To(Equal(conv.transcript()))
			tasks, _ := restored.toolkit.tasks.snapshot()
			Expect(tasks).To(HaveLen(2))
			Expect(restored.toolkit.tasks.Add("third").ID).To(Equal("3"))
			Expect(restored.validator.get("check\x00prompt")).To(Equal([]string{"missing test"}))

			script2 = []turnStep{say("Continuing.")}
			res, err := restored.RunTurn(ctx, agent.UserMessage{Text: "now the tests"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Text).To(Equal("Continuing."))

			seed := sessions2[0].seed
			Expect(seed).To(HaveLen(5))
			first := seed[0].Parts[0].(*llms.BinaryPart)
			Expect(first.Data).To(Equal([]byte("%PDF-1.7 \x00\xff")))
			Expect(first.Name).To(Equal("spec.pdf"))
			result := seed[2].Parts[0].(*llms.ToolResultPart)
			Expect(result.Attachments[0].(*llms.BinaryPart).Data).To(Equal(image))
			Expect(textOf(seed[4])).To(Equal("now the tests"), "a turn that ended on its own needs no notice")
			Expect(restored.checkTask()).To(And(ContainSubstring("look at the attached spec"), ContainSubstring("now the tests")))
		})

		It("marks a state taken during a turn as cut short", func() {
			var checkpoints []agent.StateCheckpoint
			conv.interactive.opts = agent.InteractiveOptions{
				EveryStep: true,
				OnState:   func(cp agent.StateCheckpoint) { checkpoints = append(checkpoints, cp) },
			}
			script = []turnStep{
				toolStep("call-1", "list_files", func(context.Context) llms.MessagePart {
					return llms.NewToolResultPart("call-1", "list_files", "a.go", "")
				}),
				say("done"),
			}
			_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "work"})
			Expect(err).NotTo(HaveOccurred())

			Expect(checkpoints).To(HaveLen(3))
			Expect(checkpoints[0].Reason).To(Equal(agent.StateStep))
			Expect(checkpoints[0].Step).To(Equal(1))
			Expect(checkpoints[2].Reason).To(Equal(agent.StateTurnEnd))
			Expect(checkpoints[2].Turn).To(Equal(1))

			end, err := decodeState(checkpoints[2].State)
			Expect(err).NotTo(HaveOccurred())
			Expect(end.Notice).To(BeEmpty())
			Expect(end.Transcript).To(HaveLen(4))

			mid, err := decodeState(checkpoints[0].State)
			Expect(err).NotTo(HaveOccurred())
			Expect(mid.Notice).To(Equal(restartNotice))
			Expect(mid.Transcript).To(HaveLen(3))

			var script2 []turnStep
			var sessions2 []*turnSession
			restored := newInteractiveConversation(&script2, &sessions2)
			restored.applyState(mid)
			script2 = []turnStep{say("ok")}
			_, err = restored.RunTurn(ctx, agent.UserMessage{Text: "continue"})
			Expect(err).NotTo(HaveOccurred())
			seed := sessions2[0].seed
			Expect(textOf(seed[len(seed)-1])).To(Equal(restartNotice + "\n\ncontinue"))
		})

		It("refuses a state without a version or from a newer build", func() {
			_, err := decodeState([]byte(`{"transcript":[]}`))
			Expect(err).To(MatchError(ContainSubstring("no version")))
			_, err = decodeState([]byte(`{"version":99}`))
			Expect(err).To(MatchError(ContainSubstring("newer")))
			_, err = decodeState([]byte(`not json`))
			Expect(err).To(HaveOccurred())
		})

		It("repairs a restored transcript that ends on a tool call", func() {
			data, err := json.Marshal(conversationState{
				Version: 1,
				Transcript: []*llms.Message{
					llms.NewMessage(llms.RoleUser, llms.NewTextPart("go")),
					llms.NewMessage(llms.RoleAssistant, llms.NewToolCallPart("c1", "exec_command", "{}")),
				},
			})
			Expect(err).NotTo(HaveOccurred())
			state, err := decodeState(data)
			Expect(err).NotTo(HaveOccurred())
			conv.applyState(state)
			expectValid(conv.transcript())
		})
	})
})

var _ = Describe("ask_user availability", func() {
	names := func(tools []llms.ToolDef) []string {
		var out []string
		for _, t := range tools {
			out = append(out, t.Name())
		}
		return out
	}

	It("is offered to the parent of an interactive conversation only", func() {
		tk := NewCodingToolkitWithOpts(CodingToolkitOpts{})
		Expect(names(tk.Tools())).NotTo(ContainElement("ask_user"))

		tk.ask = &askState{}
		Expect(names(tk.Tools())).To(ContainElement("ask_user"))
		Expect(names(tk.ReadOnlyTools())).To(ContainElement("ask_user"))

		Expect(names(fullTools(SubAgentDeps{}))).NotTo(ContainElement("ask_user"))
		Expect(names(fullTools(SubAgentDeps{ReadOnly: true}))).NotTo(ContainElement("ask_user"))
		Expect(names(readOnlyTools(SubAgentDeps{}))).NotTo(ContainElement("ask_user"))
	})
})

var _ = Describe("repairTranscript", func() {
	It("completes a partial result message with the missing results first", func() {
		msgs := []*llms.Message{
			llms.NewMessage(llms.RoleAssistant,
				llms.NewToolCallPart("a", "read_file", "{}"),
				llms.NewToolCallPart("b", "exec_command", "{}")),
			llms.NewMessage(llms.RoleUser,
				llms.NewToolResultPart("a", "read_file", "content", ""),
				llms.NewTextPart("note")),
		}
		out := repairTranscript(msgs, "stopped")
		Expect(out).To(HaveLen(2))
		Expect(out[1].Parts).To(Equal([]llms.MessagePart{
			llms.NewToolResultPart("a", "read_file", "content", ""),
			&llms.ToolResultPart{ID: "b", Name: "exec_command", Error: "stopped"},
			llms.NewTextPart("note"),
		}))
		Expect(msgs[1].Parts).To(HaveLen(2), "the input is not changed")
	})

	It("inserts a result message before a user message that has none", func() {
		msgs := []*llms.Message{
			llms.NewMessage(llms.RoleAssistant, llms.NewToolCallPart("a", "read_file", "{}")),
			llms.NewMessage(llms.RoleUser, llms.NewTextPart("hello")),
		}
		out := repairTranscript(msgs, "stopped")
		Expect(out).To(HaveLen(3))
		expectValid(out)
		Expect(textOf(out[2])).To(Equal("hello"))
	})

	It("leaves a valid transcript as it is", func() {
		msgs := []*llms.Message{
			llms.NewMessage(llms.RoleUser, llms.NewTextPart("go")),
			llms.NewMessage(llms.RoleAssistant, llms.NewToolCallPart("a", "read_file", "{}")),
			llms.NewMessage(llms.RoleUser, llms.NewToolResultPart("a", "read_file", "x", "")),
			llms.NewMessage(llms.RoleAssistant, llms.NewTextPart("done")),
		}
		Expect(repairTranscript(msgs, "stopped")).To(Equal(msgs))
	})
})

var _ = Describe("summary transcript", func() {
	// longConversation builds turns of a request, a tool call with a large
	// result, and a reply.
	longConversation := func(turns int) []*llms.Message {
		var msgs []*llms.Message
		for i := 0; i < turns; i++ {
			id := fmt.Sprintf("c%d", i)
			msgs = append(msgs,
				llms.NewMessage(llms.RoleUser, llms.NewTextPart(fmt.Sprintf("request %d", i)),
					llms.NewBinaryPart("image/png", make([]byte, 5000)).WithName("shot.png")),
				llms.NewMessage(llms.RoleAssistant, &llms.ThinkingPart{Text: strings.Repeat("hmm ", 500)},
					llms.NewToolCallPart(id, "exec_command", `{"command":"make"}`)),
				llms.NewMessage(llms.RoleUser, llms.NewToolResultPart(id, "exec_command", strings.Repeat("output line\n", 1000), "")),
				llms.NewMessage(llms.RoleAssistant, llms.NewTextPart(fmt.Sprintf("reply %d", i))),
			)
		}
		return msgs
	}

	It("keeps a transcript that fits as it is", func() {
		var script []turnStep
		var sessions []*turnSession
		conv := newInteractiveConversation(&script, &sessions)
		conv.history = longConversation(1)
		Expect(conv.summaryTranscript()).To(Equal(conv.history))
	})

	It("condenses tool results, files and reasoning", func() {
		msgs := longConversation(3)
		out := condenseTranscript(msgs, 1<<30, nil)
		Expect(out).To(HaveLen(len(msgs)))
		Expect(transcriptSize(out)).To(BeNumerically("<", transcriptSize(msgs)/5))
		Expect(textOf(out[0])).To(ContainSubstring(`[file "shot.png" (image/png) left out of this copy]`))
		Expect(out[1].Parts).To(HaveLen(1), "reasoning is dropped")
		Expect(out[2].Parts[0].(*llms.ToolResultPart).Text).To(ContainSubstring("more bytes left out"))
		expectValid(out)
	})

	It("leaves out early messages when the condensed copy is still too large", func() {
		msgs := longConversation(40)
		requests := make([]string, 40)
		for i := range requests {
			requests[i] = fmt.Sprintf("request %d", i)
		}
		budget := 20_000
		out := condenseTranscript(msgs, budget, requests)
		Expect(transcriptSize(out)).To(BeNumerically("<=", budget))
		Expect(textOf(out[0])).To(HavePrefix("request 0"))
		Expect(textOf(out[1])).To(And(ContainSubstring("left out"), ContainSubstring("40. request 39")))
		Expect(textOf(out[len(out)-1])).To(Equal("reply 39"))
		Expect(hasToolResults(out[2])).To(BeFalse(), "the kept tail starts at a request")
		expectValid(out)
	})
})

var _ = Describe("interactive state concurrency", func() {
	It("exports and enqueues safely while a turn runs", func() {
		var script []turnStep
		var sessions []*turnSession
		conv := newInteractiveConversation(&script, &sessions)
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for i := 0; i < 50; i++ {
			script = append(script, toolStep(fmt.Sprintf("c%d", i), "list_files", func(context.Context) llms.MessagePart {
				return llms.NewToolResultPart("x", "list_files", "", "")
			}))
		}
		script = append(script, say("done"))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, err := conv.ExportState()
					Expect(err).NotTo(HaveOccurred())
				}
			}
		}()
		_, err := conv.RunTurn(context.Background(), agent.UserMessage{Text: "go"})
		close(stop)
		wg.Wait()
		Expect(err).NotTo(HaveOccurred())
	})
})
