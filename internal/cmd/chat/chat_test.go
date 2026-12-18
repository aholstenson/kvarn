package chat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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
	// sendRejections is how many SendMessage calls fail with an error that
	// a retry cannot fix.
	sendRejections int
	watchScripts   []func(kvarnv1connect.OrchestratorServiceWatchSessionServerStream) error
	diff           *v1.GetSessionDiffResponse
	diffReqs       []*v1.GetSessionDiffRequest
	budgets        []float64
	submits        []*v1.SubmitSessionRequest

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
	if f.sendRejections > 0 {
		f.sendRejections--
		return nil, connect.NewError(connect.CodeInvalidArgument, "rejected")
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

func (f *fakeOrchestrator) SubmitSession(_ context.Context, req *v1.SubmitSessionRequest) (*v1.SubmitSessionResponse, error) {
	f.mu.Lock()
	f.submits = append(f.submits, req)
	f.mu.Unlock()
	return &v1.SubmitSessionResponse{PreviousState: f.record("submit")}, nil
}

func (f *fakeOrchestrator) submitRequests() []*v1.SubmitSessionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.submits)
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
	f.mu.Lock()
	f.diffReqs = append(f.diffReqs, req)
	f.mu.Unlock()
	return f.diff, nil
}

func (f *fakeOrchestrator) diffRequests() []*v1.GetSessionDiffRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*v1.GetSessionDiffRequest(nil), f.diffReqs...)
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

// writeFile writes a file into a new temporary directory and returns its path.
func writeFile(name, content string) string {
	p := filepath.Join(GinkgoT().TempDir(), name)
	Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
	return p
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

		It("asks for the revision of the pull request text with /submit pr-text", func() {
			s := attach(false)
			Eventually(s.out).Should(gbytes.Say("Chat with session s1"))

			s.lines <- "/submit pr-text"
			s.lines <- "/submit something"
			s.lines <- "/submit"
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))

			submits := fake.submitRequests()
			Expect(submits).To(HaveLen(2), "an unknown argument is refused before the call")
			Expect(submits[0].RevisePullRequestText).To(BeTrue())
			Expect(submits[1].RevisePullRequestText).To(BeFalse())
			Expect(s.errors()).To(ContainSubstring("Usage: /submit [pr-text]"))
		})

		It("shows the live diff with /diff live and says where it came from", func() {
			fake.diff = &v1.GetSessionDiffResponse{
				Diff:           "diff --git a/main.go b/main.go\n+fixed\n",
				ChangedPaths:   []string{"main.go"},
				Source:         v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT,
				Revision:       "0123456789abcdef",
				FallbackReason: "the session is suspended",
			}
			s := attach(false)
			Eventually(s.out).Should(gbytes.Say("Chat with session s1"))

			s.lines <- "/diff live 500"
			s.lines <- "/diff"
			s.lines <- "/diff live lots"
			s.lines <- "/quit"
			Eventually(s.done).Should(Receive(BeNil()))

			reqs := fake.diffRequests()
			Expect(reqs).To(HaveLen(2), "a /diff with a wrong argument asks for nothing")
			Expect(reqs[0].Source).To(Equal(v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE))
			Expect(reqs[0].MaxBytes).To(Equal(int64(500)))
			Expect(reqs[1].Source).To(Equal(v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT))
			Expect(s.errors()).To(ContainSubstring("== last checkpoint, revision 0123456789ab =="))
			Expect(s.errors()).To(ContainSubstring("Showing the last checkpoint: the session is suspended."))
			Expect(strings.Count(s.errors(), "== last checkpoint")).To(Equal(1), "only /diff live says where the diff came from")
			Expect(s.errors()).To(ContainSubstring("Usage: /diff [live] [MAX-BYTES]"))
			Expect(strings.Count(s.output(), "+fixed")).To(Equal(2))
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

		It("passes --pr-text to the submit", func() {
			out := gbytes.NewBuffer()
			cmd := &SubmitCmd{connectFlags: connectFlags{Addr: addr}, sessionArg: sessionArg{SessionID: "s1"}}
			Expect(cmd.run(ctx, out)).To(Succeed())
			cmd.PRText = true
			Expect(cmd.run(ctx, out)).To(Succeed())

			submits := fake.submitRequests()
			Expect(submits).To(HaveLen(2))
			Expect(submits[0].SessionId).To(Equal("s1"))
			Expect(submits[0].RevisePullRequestText).To(BeFalse())
			Expect(submits[1].RevisePullRequestText).To(BeTrue())
			Expect(string(out.Contents())).To(ContainSubstring("Follow the progress with: kvarn chat attach s1"))
		})

		It("uses the idempotency key it is given", func() {
			cmd := &SendCmd{connectFlags: connectFlags{Addr: addr}, SessionID: "s1", Text: "hi", IdempotencyKey: "k-1"}
			Expect(cmd.run(ctx, strings.NewReader(""), gbytes.NewBuffer())).To(Succeed())
			Expect(fake.sent()[0].IdempotencyKey).To(Equal("k-1"))
		})
	})
	Describe("composing a message", func() {
		feed := func(c *composer, lines ...string) []composed {
			var out []composed
			for _, l := range lines {
				if msg, done := c.add(l); done {
					out = append(out, msg)
				}
			}
			return out
		}

		It("joins lines that end in a backslash", func() {
			var c composer
			msgs := feed(&c, `first \`, `second\`, "third")
			Expect(msgs).To(Equal([]composed{{text: "first \nsecond\nthird", multi: true}}))
			Expect(c.active()).To(BeFalse())
		})

		It("sends the lines between two fences as they are", func() {
			var c composer
			msgs := feed(&c, `  """ `, "/submit", `ends in \`, "", "  indented", `"""`)
			Expect(msgs).To(Equal([]composed{{text: "/submit\nends in \\\n\n  indented", multi: true, block: true}}))
		})

		It("takes a line with other text next to the quotes as text", func() {
			var c composer
			Expect(feed(&c, `"""quoted"""`)).To(Equal([]composed{{text: `"""quoted"""`}}))
		})

		It("shows a prompt that says which form is open", func() {
			var c composer
			c.add(`"""`)
			Expect(c.prompt()).To(Equal(`"""> `))
			c.reset()
			c.add(`a \`)
			Expect(c.prompt()).To(Equal("...> "))
		})
	})

	Describe("splitting the arguments of /attach", func() {
		It("reads quotes and backslashes the way a shell does", func() {
			Expect(splitArgs(`a.txt  "my file.png" 'it''s' prompt=x\ y.pdf`)).To(Equal([]string{"a.txt", "my file.png", "its", "prompt=x y.pdf"}))
			Expect(splitArgs("")).To(BeEmpty())
		})

		It("refuses an open quote", func() {
			_, err := splitArgs(`"no end`)
			Expect(err).To(MatchError(ContainSubstring("not closed")))
		})
	})

	Describe("multi-line messages in the chat view", func() {
		BeforeEach(func() {
			fake = newFake("awaiting_input")
			addr = fake.serve()
		})

		It("sends a message continued with backslashes as one message", func() {
			s := attach(true)
			Eventually(s.output).Should(ContainSubstring("[waiting] you> "))
			s.lines <- `fix the bug \`
			Eventually(s.output).Should(ContainSubstring("...> "))
			s.lines <- "and add a test"
			Eventually(fake.sent).Should(HaveLen(1))
			Expect(fake.sent()[0].Text).To(Equal("fix the bug \nand add a test"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("sends a block as written, with slash lines as text", func() {
			s := attach(true)
			Eventually(s.output).Should(ContainSubstring("[waiting] you> "))
			s.lines <- `"""`
			Eventually(s.output).Should(ContainSubstring(`"""> `))
			for _, l := range []string{"Here is the log:", "/submit", "  2", `"""`} {
				s.lines <- l
			}
			Eventually(fake.sent).Should(HaveLen(1))
			Expect(fake.sent()[0].Text).To(Equal("Here is the log:\n/submit\n  2"))
			Expect(fake.recorded()).To(BeEmpty(), "a slash line in a block is not a command")
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("keeps the // escape on the first line of a continued message", func() {
			s := attach(false)
			s.lines <- `//etc/hosts \`
			s.lines <- "is wrong"
			Eventually(fake.sent).Should(HaveLen(1))
			Expect(fake.sent()[0].Text).To(Equal("/etc/hosts \nis wrong"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("says so when a block is empty and sends nothing", func() {
			s := attach(false)
			s.lines <- `"""`
			s.lines <- "  "
			s.lines <- `"""`
			Eventually(s.errOut).Should(gbytes.Say("The message is empty; nothing was sent."))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(fake.sent()).To(BeEmpty())
		})

		It("discards an unfinished block on Ctrl-C without interrupting the turn", func() {
			s := attach(true)
			fake.events <- update(1, turnStarted(1))
			Eventually(s.output).Should(ContainSubstring("[working] you> "))
			s.lines <- `"""`
			s.lines <- "half a thought"
			s.signals <- os.Interrupt
			Eventually(s.output).Should(ContainSubstring("Discarded the unfinished message."))
			Eventually(s.output).Should(HaveSuffix("[working] you> "))

			s.lines <- "a new message"
			Eventually(fake.sent).Should(HaveLen(1))
			Expect(fake.sent()[0].Text).To(Equal("a new message"))
			Expect(fake.recorded()).To(BeEmpty())
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("sends nothing and says so when the input ends inside a block", func() {
			s := attach(false)
			s.lines <- `"""`
			s.lines <- "never finished"
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
			Expect(s.errors()).To(ContainSubstring("The input ended inside an unfinished message; nothing was sent."))
			Expect(s.output()).To(ContainSubstring("Detached."))
			Expect(fake.sent()).To(BeEmpty())
		})

		It("documents both forms in /help", func() {
			s := attach(false)
			s.lines <- "/help"
			Eventually(s.out).Should(gbytes.Say(`End a line with \\ to continue`))
			Expect(s.output()).To(ContainSubstring(`type """ on a line of its own`))
			Expect(s.output()).To(ContainSubstring("/attachments"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})
	})

	Describe("attachments in the chat view", func() {
		BeforeEach(func() {
			fake = newFake("awaiting_input")
			addr = fake.serve()
		})

		It("stages files, lists them and sends them with the next message", func() {
			notes := writeFile("notes.txt", "remember the edge case\n")
			spaced := writeFile("my log.txt", strings.Repeat("x", 2048))

			s := attach(true)
			Eventually(s.output).Should(ContainSubstring("[waiting] you> "))
			s.lines <- `/attach ` + notes + ` "vm=` + spaced + `"`
			Eventually(s.out).Should(gbytes.Say(`Staged notes.txt \(23 B, text/plain; charset=utf-8\)\.`))
			Eventually(s.out).Should(gbytes.Say(`Staged my log.txt \(2.0 KiB, text/plain; charset=utf-8, delivery vm\)\.`))
			Eventually(s.out).Should(gbytes.Say(`The next message sends 2 files \(2.0 KiB\)\.`))
			Eventually(s.output).Should(ContainSubstring("[waiting, 2 files] you> "))

			s.lines <- "/attachments"
			Eventually(s.out).Should(gbytes.Say(`  notes.txt \(23 B, .*\) from ` + regexp.QuoteMeta(notes)))
			Expect(fake.sent()).To(BeEmpty())

			s.lines <- "look at these"
			Eventually(fake.sent).Should(HaveLen(1))
			sent := fake.sent()[0]
			Expect(sent.Text).To(Equal("look at these"))
			Expect(sent.Attachments).To(HaveLen(2))
			Expect(sent.Attachments[0].Name).To(Equal("notes.txt"))
			Expect(string(sent.Attachments[0].Data)).To(Equal("remember the edge case\n"))
			Expect(sent.Attachments[0].Delivery).To(Equal(v1.AttachmentDelivery_ATTACHMENT_DELIVERY_UNSPECIFIED))
			Expect(sent.Attachments[1].Name).To(Equal("my log.txt"))
			Expect(sent.Attachments[1].Delivery).To(Equal(v1.AttachmentDelivery_ATTACHMENT_DELIVERY_VM))
			Expect(sent.Attachments[1].MediaType).To(BeEmpty(), "the orchestrator detects the type")
			Eventually(s.out).Should(gbytes.Say("Sent with 2 files."))

			By("sending the next message without them")
			s.lines <- "and one more thing"
			Eventually(fake.sent).Should(HaveLen(2))
			Expect(fake.sent()[1].Attachments).To(BeEmpty())
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("refuses a file the orchestrator would refuse and stages nothing of that command", func() {
			good := writeFile("a.txt", "a")
			again := writeFile("a.txt", "another a")
			binary := writeFile("blob.bin", "\x00\x01\x02\x03")

			s := attach(false)
			s.lines <- "/attach " + filepath.Join(filepath.Dir(good), "missing.txt")
			Eventually(s.errOut).Should(gbytes.Say("Nothing staged: attachment: .*missing.txt"))
			s.lines <- "/attach " + good
			Eventually(s.out).Should(gbytes.Say("Staged a.txt"))
			s.lines <- "/attach " + again
			Eventually(s.errOut).Should(gbytes.Say(`Nothing staged: attachment "a.txt" is given more than once`))
			s.lines <- "/attach prompt=" + binary
			Eventually(s.errOut).Should(gbytes.Say(`Nothing staged: attachment "blob.bin": a application/octet-stream file cannot go into the prompt`))
			s.lines <- "/attach"
			Eventually(s.errOut).Should(gbytes.Say(`Usage: /attach \[DELIVERY=\]PATH\.\.\.`))
			s.lines <- "/attachments"
			Eventually(s.out).Should(gbytes.Say(`The next message sends 1 file \(1 B\)\.`))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("keeps the files staged when a send fails", func() {
			fake.sendRejections = 1
			s := attach(false)
			s.lines <- "/attach " + writeFile("a.txt", "a")
			s.lines <- "first try"
			Eventually(s.errOut).Should(gbytes.Say("Message not sent: .*rejected"))
			Eventually(s.errOut).Should(gbytes.Say("The 1 file stay staged for the next message."))

			s.lines <- "second try"
			Eventually(fake.sent).Should(HaveLen(2))
			Expect(fake.sent()[1].Attachments).To(HaveLen(1))
			Expect(fake.sent()[1].IdempotencyKey).NotTo(Equal(fake.sent()[0].IdempotencyKey))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("removes staged files with /unattach and stays in the chat", func() {
			s := attach(false)
			s.lines <- "/unattach"
			Eventually(s.out).Should(gbytes.Say("No files are staged."))
			s.lines <- "/attach " + writeFile("a.txt", "a")
			s.lines <- "/unattach"
			Eventually(s.out).Should(gbytes.Say("Removed 1 file. The next message goes without files."))
			s.lines <- "plain"
			Eventually(fake.sent).Should(HaveLen(1))
			Expect(fake.sent()[0].Attachments).To(BeEmpty())
			Consistently(s.done).ShouldNot(Receive())
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("sends staged files without text with /send", func() {
			s := attach(false)
			s.lines <- "/send"
			Eventually(s.errOut).Should(gbytes.Say("No files are staged."))
			s.lines <- "/attach " + writeFile("shot.txt", "pixels")
			s.lines <- "/send"
			Eventually(fake.sent).Should(HaveLen(1))
			Expect(fake.sent()[0].Text).To(BeEmpty())
			Expect(fake.sent()[0].Attachments).To(HaveLen(1))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})
	})

	Describe("one-shot messages", func() {
		BeforeEach(func() {
			fake = newFake("awaiting_input")
			addr = fake.serve()
		})

		send := func(cmd *SendCmd, stdin string) error {
			cmd.connectFlags = connectFlags{Addr: addr}
			cmd.SessionID = "s1"
			return cmd.run(ctx, strings.NewReader(stdin), gbytes.NewBuffer())
		}

		It("reads a multi-line message from --file", func() {
			p := writeFile("msg.md", "line one\n/not a command\nline three\n")
			Expect(send(&SendCmd{File: p}, "")).To(Succeed())
			Expect(fake.sent()[0].Text).To(Equal("line one\n/not a command\nline three\n"))
		})

		It("reads the message from stdin with --file -", func() {
			Expect(send(&SendCmd{File: "-"}, "piped\ntext")).To(Succeed())
			Expect(fake.sent()[0].Text).To(Equal("piped\ntext"))
		})

		It("refuses text and --file together", func() {
			err := send(&SendCmd{Text: "hi", File: writeFile("m", "x")}, "")
			Expect(err).To(MatchError(ContainSubstring("not both")))
			Expect(fake.sent()).To(BeEmpty())
		})

		It("sends files with --attach, also without text", func() {
			p := writeFile("trace.txt", "stack")
			Expect(send(&SendCmd{Attach: []string{"both=" + p}}, "")).To(Succeed())
			sent := fake.sent()[0]
			Expect(sent.Text).To(BeEmpty())
			Expect(sent.Attachments).To(HaveLen(1))
			Expect(sent.Attachments[0].Name).To(Equal("trace.txt"))
			Expect(sent.Attachments[0].Delivery).To(Equal(v1.AttachmentDelivery_ATTACHMENT_DELIVERY_BOTH))
		})

		It("refuses an empty message and a bad file before it sends", func() {
			Expect(send(&SendCmd{}, "")).To(MatchError(ContainSubstring("the message is empty")))
			Expect(send(&SendCmd{File: "-"}, "  \n")).To(MatchError(ContainSubstring("the message is empty")))
			err := send(&SendCmd{Text: "hi", Attach: []string{"prompt=" + writeFile("b.bin", "\x00\x01")}}, "")
			Expect(err).To(MatchError(ContainSubstring("cannot go into the prompt")))
			Expect(fake.sent()).To(BeEmpty())
		})

		It("retries a send with files under the same idempotency key", func() {
			fake.sendFailures = 1
			Expect(send(&SendCmd{Text: "hi", Attach: []string{writeFile("a.txt", "a")}}, "")).To(Succeed())
			sends := fake.sent()
			Expect(sends).To(HaveLen(2))
			Expect(sends[1].IdempotencyKey).To(Equal(sends[0].IdempotencyKey))
			Expect(sends[1].Attachments).To(HaveLen(1))
		})

		It("starts a session with the first message from --file and its files", func() {
			s, t := newSession(false)
			p := writeFile("task.md", "step one\nstep two\n")
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha", File: p,
				Attach: []string{writeFile("spec.txt", "spec")}, Detach: true}
			Expect(cmd.run(ctx, t)).To(Succeed())
			Expect(s.output()).To(Equal("Session: s1\n"))
			Expect(fake.starts[0].Prompt).To(Equal("step one\nstep two\n"))
			Expect(fake.starts[0].Attachments).To(HaveLen(1))
		})

		It("starts a session with the first message from stdin only with --detach", func() {
			_, t := newSession(false)
			t.in = strings.NewReader("from stdin\n")
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha", Prompt: "-"}
			Expect(cmd.run(ctx, t)).To(MatchError(ContainSubstring("needs --detach")))
			Expect(fake.starts).To(BeEmpty())

			cmd.Detach = true
			Expect(cmd.run(ctx, t)).To(Succeed())
			Expect(fake.starts[0].Prompt).To(Equal("from stdin\n"))
		})

		It("takes a block when it asks for the first message", func() {
			s, t := newSession(true)
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha"}
			s.start(func() error { return cmd.run(ctx, t) })

			Eventually(s.out).Should(gbytes.Say("What should the agent do\\? "))
			s.lines <- `"""`
			Eventually(s.out).Should(gbytes.Say(`"""> `))
			s.lines <- "first line"
			s.lines <- "second line"
			s.lines <- `"""`
			Eventually(s.out).Should(gbytes.Say("Session: s1"))
			Expect(fake.starts[0].Prompt).To(Equal("first line\nsecond line"))
			close(s.lines)
			Eventually(s.done).Should(Receive(BeNil()))
		})

		It("gives up on the first message on Ctrl-C", func() {
			s, t := newSession(true)
			cmd := &StartCmd{connectFlags: connectFlags{Addr: addr}, Project: "alpha"}
			s.start(func() error { return cmd.run(ctx, t) })
			Eventually(s.out).Should(gbytes.Say("What should the agent do\\? "))
			s.signals <- os.Interrupt
			Eventually(s.done).Should(Receive(MatchError(ContainSubstring("no prompt given"))))
			Expect(fake.starts).To(BeEmpty())
		})
	})
})
