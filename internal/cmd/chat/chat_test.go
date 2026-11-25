package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
)

// fakeOrchestrator records the calls the chat makes and streams the events a
// spec pushes. Each WatchSession call runs the next entry of watchScripts, and
// the stream from events once the scripts run out.
type fakeOrchestrator struct {
	kvarnv1connect.UnimplementedOrchestratorServiceHandler

	mu          sync.Mutex
	state       string
	interactive bool
	starts      []*v1.StartJobRequest
	sends       []*v1.SendMessageRequest
	calls       []string
	watchFrom   []int64
	// sendFailures is how many SendMessage calls fail as unavailable before
	// one succeeds.
	sendFailures int
	watchScripts []func(kvarnv1connect.OrchestratorServiceWatchSessionServerStream) error
	diff         *v1.GetSessionDiffResponse
	budgets      []float64

	events chan *v1.SessionUpdate
}

func newFake(state string) *fakeOrchestrator {
	return &fakeOrchestrator{
		state:       state,
		interactive: true,
		events:      make(chan *v1.SessionUpdate, 64),
		diff:        &v1.GetSessionDiffResponse{},
	}
}

func (f *fakeOrchestrator) serve() string {
	server := connect.NewServer()
	kvarnv1connect.RegisterOrchestratorServiceHandler(server, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server)
	hs := httptest.NewServer(mux)
	DeferCleanup(func() {
		hs.CloseClientConnections()
		hs.Close()
	})
	return hs.URL
}

func (f *fakeOrchestrator) StartJob(_ context.Context, req *v1.StartJobRequest) (*v1.StartJobResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, req)
	return &v1.StartJobResponse{SessionId: "s1"}, nil
}

func (f *fakeOrchestrator) GetSession(_ context.Context, req *v1.GetSessionRequest) (*v1.GetSessionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &v1.GetSessionResponse{SessionId: req.SessionId, State: f.state, Interactive: f.interactive}, nil
}

func (f *fakeOrchestrator) WatchSession(ctx context.Context, req *v1.WatchSessionRequest, stream kvarnv1connect.OrchestratorServiceWatchSessionServerStream) error {
	f.mu.Lock()
	call := len(f.watchFrom)
	f.watchFrom = append(f.watchFrom, req.FromSequence)
	var script func(kvarnv1connect.OrchestratorServiceWatchSessionServerStream) error
	if call < len(f.watchScripts) {
		script = f.watchScripts[call]
	}
	f.mu.Unlock()
	if script != nil {
		return script(stream)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-f.events:
			if !ok {
				return nil
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

func (f *fakeOrchestrator) SendMessage(_ context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, req)
	if f.sendFailures > 0 {
		f.sendFailures--
		return nil, connect.NewError(connect.CodeUnavailable, "unavailable")
	}
	return &v1.SendMessageResponse{Sequence: int64(len(f.sends)), Queued: f.state == "running"}, nil
}

func (f *fakeOrchestrator) record(call string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.state
}

func (f *fakeOrchestrator) InterruptSession(_ context.Context, _ *v1.InterruptSessionRequest) (*v1.InterruptSessionResponse, error) {
	return &v1.InterruptSessionResponse{PreviousState: f.record("interrupt")}, nil
}

func (f *fakeOrchestrator) SubmitSession(_ context.Context, _ *v1.SubmitSessionRequest) (*v1.SubmitSessionResponse, error) {
	return &v1.SubmitSessionResponse{PreviousState: f.record("submit")}, nil
}

func (f *fakeOrchestrator) SuspendSession(_ context.Context, _ *v1.SuspendSessionRequest) (*v1.SuspendSessionResponse, error) {
	return &v1.SuspendSessionResponse{PreviousState: f.record("suspend")}, nil
}

func (f *fakeOrchestrator) ResumeSession(_ context.Context, _ *v1.ResumeSessionRequest) (*v1.ResumeSessionResponse, error) {
	return &v1.ResumeSessionResponse{PreviousState: f.record("resume")}, nil
}

func (f *fakeOrchestrator) EndSession(_ context.Context, req *v1.EndSessionRequest) (*v1.EndSessionResponse, error) {
	return &v1.EndSessionResponse{PreviousState: f.record("end:" + req.Reason)}, nil
}

// RaiseSessionBudget accepts a total up to a ceiling of 80, as the real
// orchestrator does for a session that has spent 20.
func (f *fakeOrchestrator) RaiseSessionBudget(_ context.Context, req *v1.RaiseSessionBudgetRequest) (*v1.RaiseSessionBudgetResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.budgets = append(f.budgets, req.MaxUsd)
	if req.MaxUsd > 80 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "the budget is above the ceiling")
	}
	return &v1.RaiseSessionBudgetResponse{MaxUsd: req.MaxUsd, CeilingUsd: 80, SpentUsd: 20}, nil
}

func (f *fakeOrchestrator) raised() []float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.budgets)
}

func (f *fakeOrchestrator) GetSessionDiff(_ context.Context, req *v1.GetSessionDiffRequest) (*v1.GetSessionDiffResponse, error) {
	f.record("diff")
	return f.diff, nil
}

func (f *fakeOrchestrator) sent() []*v1.SendMessageRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*v1.SendMessageRequest(nil), f.sends...)
}

func (f *fakeOrchestrator) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeOrchestrator) watches() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.watchFrom...)
}

// chatSession is a running chat view with the input, output and Ctrl-C a person
// would have.
type chatSession struct {
	lines   chan string
	out     *gbytes.Buffer
	errOut  *gbytes.Buffer
	signals chan os.Signal
	done    chan error
}

func newSession(tty bool) (*chatSession, terminal) {
	s := &chatSession{
		lines:   make(chan string),
		out:     gbytes.NewBuffer(),
		errOut:  gbytes.NewBuffer(),
		signals: make(chan os.Signal, 1),
		done:    make(chan error, 1),
	}
	return s, terminal{lines: s.lines, out: s.out, errOut: s.errOut, tty: tty, signals: s.signals}
}

func (s *chatSession) start(fn func() error) {
	go func() { s.done <- fn() }()
}

func (s *chatSession) output() string { return string(s.out.Contents()) }

func (s *chatSession) errors() string { return string(s.errOut.Contents()) }

func update(seq int64, ev any) *v1.SessionUpdate {
	u := &v1.SessionUpdate{SessionId: "s1", Sequence: seq}
	switch e := ev.(type) {
	case *v1.StateChange:
		u.Event = &v1.SessionUpdate_StateChange{StateChange: e}
	case *v1.Turn:
		u.Event = &v1.SessionUpdate_Turn{Turn: e}
	case *v1.AgentMessage:
		u.Event = &v1.SessionUpdate_AgentMessage{AgentMessage: e}
	case *v1.InputRequested:
		u.Event = &v1.SessionUpdate_InputRequested{InputRequested: e}
	case *v1.UserMessage:
		u.Event = &v1.SessionUpdate_UserMessage{UserMessage: e}
	default:
		Fail("unknown event type")
	}
	return u
}

func turnStarted(n int32) *v1.Turn {
	return &v1.Turn{Phase: v1.TurnPhase_TURN_PHASE_STARTED, Turn: n}
}

func turnEnded(n int32, outcome v1.TurnOutcome) *v1.Turn {
	return &v1.Turn{Phase: v1.TurnPhase_TURN_PHASE_ENDED, Turn: n, Outcome: outcome}
}

var _ = Describe("kvarn chat", func() {
	var (
		fake *fakeOrchestrator
		addr string
		ctx  context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	attach := func(tty bool) *chatSession {
		s, t := newSession(tty)
		cmd := &AttachCmd{connectFlags: connectFlags{Addr: addr}, SessionID: "s1", Resume: true}
		s.start(func() error { return cmd.run(ctx, t) })
		return s
	}

	Describe("start", func() {
		BeforeEach(func() {
			fake = newFake("pending")
			addr = fake.serve()
		})

		It("starts an interactive session, shows its events and sends what the user types", func() {
			s, t := newSession(true)
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha", Prompt: "fix the login bug", Mode: "implement"}
			s.start(func() error { return cmd.run(ctx, t) })

			Eventually(s.out).Should(gbytes.Say("Session: s1"))
			Expect(fake.starts).To(HaveLen(1))
			Expect(fake.starts[0].Interactive).To(BeTrue())
			Expect(fake.starts[0].Prompt).To(Equal("fix the login bug"))
			Expect(fake.starts[0].Mode).To(Equal("implement"))
			Expect(fake.starts[0].Project).To(Equal("alpha"))

			fake.events <- update(1, &v1.StateChange{State: "running", Message: "agent working"})
			fake.events <- update(2, turnStarted(1))
			fake.events <- update(3, &v1.AgentMessage{Text: "Which file has the bug?", Final: true})
			fake.events <- update(4, &v1.InputRequested{Turn: 1, Question: "Which file?", Choices: []string{"login.go", "session.go"}})
			fake.events <- update(5, turnEnded(1, v1.TurnOutcome_TURN_OUTCOME_INPUT_REQUESTED))
			fake.events <- update(6, &v1.StateChange{State: "awaiting_input", Message: "waiting for the user"})

			Eventually(s.output).Should(ContainSubstring("[answer 1-2] you> "))
			Expect(s.output()).To(ContainSubstring("[running] agent working"))
			Expect(s.output()).To(ContainSubstring("[turn 1] started"))
			Expect(s.output()).To(ContainSubstring("Which file has the bug?"))
			Expect(s.output()).To(ContainSubstring("  1. login.go\n  2. session.go\n"))
			Expect(s.output()).To(ContainSubstring("[turn 1] ended, waiting for an answer"))

			By("answering with a choice number")
			s.lines <- "2"
			Eventually(fake.sent).Should(HaveLen(1))
			first := fake.sent()[0]
			Expect(first.SessionId).To(Equal("s1"))
			Expect(first.Text).To(Equal("session.go"))
			Expect(first.IdempotencyKey).To(HavePrefix("cli-"))

			By("typing a free-text line")
			fake.events <- update(7, turnStarted(2))
			Eventually(s.output).Should(ContainSubstring("[working] you> "))
			s.lines <- "also add a test for it"
			Eventually(fake.sent).Should(HaveLen(2))
			second := fake.sent()[1]
			Expect(second.Text).To(Equal("also add a test for it"))
			Expect(second.IdempotencyKey).NotTo(BeEmpty())
			Expect(second.IdempotencyKey).NotTo(Equal(first.IdempotencyKey))

			By("detaching at the end of input")
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(s.output()).To(ContainSubstring("Detached. The session stays open; return with: kvarn chat attach s1"))
		})

		It("asks for the prompt when none is given", func() {
			s, t := newSession(true)
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha", Detach: false}
			s.start(func() error { return cmd.run(ctx, t) })

			Eventually(s.out).Should(gbytes.Say("What should the agent do\\? "))
			s.lines <- "rename the config flag"
			Eventually(s.out).Should(gbytes.Say("Session: s1"))
			Expect(fake.starts[0].Prompt).To(Equal("rename the config flag"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("returns after the session ID with --detach", func() {
			s, t := newSession(false)
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha", Prompt: "go", PRRef: "42", Detach: true}
			s.start(func() error { return cmd.run(ctx, t) })

			Eventually(s.done).Should(Receive(BeNil()))
			Expect(s.output()).To(Equal("Session: s1\n"))
			Expect(fake.starts[0].GetPrRef()).To(Equal("42"))
		})
	})

	Describe("the chat view", func() {
		BeforeEach(func() {
			fake = newFake("awaiting_input")
			fake.diff = &v1.GetSessionDiffResponse{
				Diff:         "diff --git a/main.go b/main.go\n+fixed\n",
				ChangedPaths: []string{"main.go"},
			}
			addr = fake.serve()
		})

		It("calls the matching RPC for each slash command", func() {
			s := attach(false)
			Eventually(s.out).Should(gbytes.Say("Chat with session s1"))

			for _, line := range []string{"/interrupt", "/submit", "/suspend", "/resume", "/diff", "/end not needed", "yes"} {
				s.lines <- line
			}
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))

			Expect(fake.recorded()).To(Equal([]string{
				"interrupt", "submit", "suspend", "resume", "diff", "end:not needed",
			}))
			Expect(s.output()).To(ContainSubstring("Submit requested (the session was awaiting_input)."))
			Expect(s.output()).To(ContainSubstring("diff --git a/main.go b/main.go\n+fixed\n"))
			Expect(fake.sent()).To(BeEmpty())
		})

		It("sets the budget with /budget and reports a refusal", func() {
			s := attach(false)
			Eventually(s.out).Should(gbytes.Say("Chat with session s1"))

			s.lines <- "/budget $40"
			Eventually(s.out).Should(gbytes.Say(`Budget set to \$40.00 \(\$20.00 spent, ceiling \$80.00\).`))
			s.lines <- "/budget 100"
			Eventually(s.errOut).Should(gbytes.Say("Budget not changed: .*above the ceiling"))
			s.lines <- "/budget lots"
			Eventually(s.errOut).Should(gbytes.Say("Usage: /budget USD"))
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))

			Expect(fake.raised()).To(Equal([]float64{40, 100}))
			Expect(fake.sent()).To(BeEmpty())
		})

		It("keeps the session when /end is not confirmed", func() {
			s := attach(false)
			s.lines <- "/end"
			s.lines <- "no"
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(fake.recorded()).To(BeEmpty())
			Expect(s.output()).To(ContainSubstring("The session stays open."))
		})

		It("sends a // line as text that starts with a slash and refuses unknown commands", func() {
			s := attach(false)
			s.lines <- "/frobnicate"
			s.lines <- "//etc/hosts is wrong"
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))

			Expect(s.errors()).To(ContainSubstring("Unknown command /frobnicate."))
			Expect(fake.sent()).To(HaveLen(1))
			Expect(fake.sent()[0].Text).To(Equal("/etc/hosts is wrong"))
		})

		It("sends a number as text when the agent offered no choices", func() {
			s := attach(false)
			s.lines <- "3"
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(fake.sent()[0].Text).To(Equal("3"))
		})

		It("retries a send with the same idempotency key", func() {
			fake.sendFailures = 1
			s := attach(false)
			s.lines <- "hello"
			Eventually(fake.sent).Should(HaveLen(2))
			sends := fake.sent()
			Expect(sends[1].IdempotencyKey).To(Equal(sends[0].IdempotencyKey))
			Expect(sends[1].Text).To(Equal("hello"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(s.errors()).NotTo(ContainSubstring("Message not sent"))
		})

		It("interrupts a running turn on the first Ctrl-C and detaches on the second", func() {
			s := attach(true)
			fake.events <- update(1, turnStarted(3))
			Eventually(s.output).Should(ContainSubstring("[working] you> "))

			s.signals <- os.Interrupt
			Eventually(fake.recorded).Should(Equal([]string{"interrupt"}))
			Eventually(s.output).Should(ContainSubstring("Interrupting the turn."))

			s.signals <- os.Interrupt
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(fake.recorded()).To(Equal([]string{"interrupt"}))
		})

		It("detaches on Ctrl-C at the prompt", func() {
			s := attach(true)
			Eventually(s.output).Should(ContainSubstring("[waiting] you> "))
			s.signals <- os.Interrupt
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(fake.recorded()).To(BeEmpty())
			Expect(s.output()).To(ContainSubstring("Detached."))
		})

		It("draws no prompt when the input is not a terminal", func() {
			s := attach(false)
			fake.events <- update(1, &v1.StateChange{State: "awaiting_input", Message: "waiting"})
			Eventually(s.output).Should(ContainSubstring("[awaiting_input] waiting"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(s.output()).NotTo(ContainSubstring("you> "))
		})

		It("resumes a suspended session when the chat opens", func() {
			fake.state = "suspended"
			s := attach(false)
			Eventually(fake.recorded).Should(Equal([]string{"resume"}))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("connects again after the last event it received when the stream drops", func() {
			fake.watchScripts = append(fake.watchScripts, func(stream kvarnv1connect.OrchestratorServiceWatchSessionServerStream) error {
				Expect(stream.Send(update(1, &v1.StateChange{State: "running", Message: "agent working"}))).To(Succeed())
				Expect(stream.Send(update(2, &v1.AgentMessage{Text: "before the drop", Final: true}))).To(Succeed())
				// A live-only event has no sequence and must not move the cursor.
				Expect(stream.Send(update(0, &v1.StateChange{State: "running", Message: "live only"}))).To(Succeed())
				return connect.NewError(connect.CodeUnavailable, "unavailable")
			})
			s := attach(false)

			Eventually(fake.watches).Should(Equal([]int64{0, 2}))
			fake.events <- update(3, &v1.AgentMessage{Text: "after the drop", Final: true})
			Eventually(s.output).Should(ContainSubstring("after the drop"))
			Expect(strings.Count(s.output(), "before the drop")).To(Equal(1))
			Expect(s.errors()).To(ContainSubstring("connecting again after event 2"))

			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("returns when the session finishes", func() {
			fake.state = "completed"
			fake.events <- update(1, &v1.StateChange{State: "completed", Message: "ended by the user"})
			close(fake.events)
			s := attach(false)
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(s.output()).To(ContainSubstring("[completed] ended by the user"))
			Expect(s.output()).To(ContainSubstring("Session s1 has finished."))
		})
	})

	Describe("send", func() {
		BeforeEach(func() {
			fake = newFake("awaiting_input")
			addr = fake.serve()
		})

		It("reads the message from stdin and reports its sequence", func() {
			out := gbytes.NewBuffer()
			cmd := &SendCmd{connectFlags: connectFlags{Addr: addr}, SessionID: "s1", Text: "-"}
			Expect(cmd.run(ctx, strings.NewReader("from a script\n"), out)).To(Succeed())

			Expect(fake.sent()).To(HaveLen(1))
			Expect(fake.sent()[0].Text).To(Equal("from a script\n"))
			Expect(fake.sent()[0].IdempotencyKey).To(HavePrefix("cli-"))
			Expect(string(out.Contents())).To(Equal("Message 1 sent.\n"))
		})

		It("sets the budget with the budget command", func() {
			out := gbytes.NewBuffer()
			cmd := &BudgetCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}, USD: "45.5"}
			Expect(cmd.run(ctx, out)).To(Succeed())
			Expect(fake.raised()).To(Equal([]float64{45.5}))
			Expect(string(out.Contents())).To(Equal("Budget set to $45.50 ($20.00 spent, ceiling $80.00).\n"))

			cmd.USD = "-3"
			Expect(cmd.run(ctx, out)).To(MatchError(ContainSubstring("positive amount")))
			Expect(fake.raised()).To(HaveLen(1), "a bad amount is refused before the call")

			cmd.USD = "200"
			err := cmd.run(ctx, out)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})

		It("uses the idempotency key it is given", func() {
			cmd := &SendCmd{connectFlags: connectFlags{Addr: addr}, SessionID: "s1", Text: "hi", IdempotencyKey: "k-1"}
			Expect(cmd.run(ctx, strings.NewReader(""), gbytes.NewBuffer())).To(Succeed())
			Expect(fake.sent()[0].IdempotencyKey).To(Equal("k-1"))
		})
	})
})
