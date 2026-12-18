package orchestrator_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/config/credential"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/config/project"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/runner"
	"github.com/aholstenson/kvarn/internal/sandbox"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
	"github.com/aholstenson/kvarn/internal/vm"
)

// chatAgent is an interactive agent driven by the spec. By default each turn
// writes turn<N>.txt into the workspace and replies. A spec can hold a turn
// open, ask a question instead of replying, or change what a turn does.
type chatAgent struct {
	mu       sync.Mutex
	messages []agent.UserMessage
	enqueued []agent.UserMessage
	// hold, when set, keeps every turn open until it is closed, the turn is
	// interrupted, or its context ends.
	hold chan struct{}
	// question makes the next turn ask instead of reply.
	question *agent.Question
	// onTurn, when set, runs in the workspace at the start of every turn.
	onTurn func(workDir string, msg agent.UserMessage)
	// inTurn, when set, runs with the agent's context at the start of every
	// turn, as a tool call of the turn would.
	inTurn func(ctx context.Context, actx *agent.Context)
	// marksFinal makes the agent report its reply as a final message itself.
	marksFinal bool
	// spend, when set, gives the input tokens of a priced model that turn n
	// of the conversation spends. A turn that its budget stops returns the
	// context's error, as the real agent does.
	spend   func(turn int) int
	running atomic.Bool
	// summaries counts the calls to Summarize.
	summaries atomic.Int32
	// batchCtx is the context of the newest one-shot run.
	batchCtx *agent.Context
}

// spendModel is the model a chatAgent's spend is recorded against. Its price
// is $3 per million input tokens.
const spendModel = "anthropic/claude-sonnet-4-6"

// spendRecorder records token use the way a provider call does.
type spendRecorder struct{ counters map[string]int }

func (s *spendRecorder) Counter(string) llms.Counter { return noopLLMCounter{} }
func (s *spendRecorder) GetCounters() map[string]int { return s.counters }

type noopLLMCounter struct{}

func (noopLLMCounter) Add(int) {}

func (a *chatAgent) Start(_ context.Context, actx *agent.Context) (agent.Conversation, error) {
	a.mu.Lock()
	a.batchCtx = actx
	a.mu.Unlock()
	return &scriptedConversation{a: &scriptedAgent{title: "batch"}, agentCtx: actx}, nil
}

func (a *chatAgent) batchContext() *agent.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.batchCtx
}

func (a *chatAgent) StartInteractive(_ context.Context, actx *agent.Context, _ agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	return &chatConversation{a: a, actx: actx}, nil
}

func (a *chatAgent) RestoreInteractive(ctx context.Context, actx *agent.Context, _ []byte, opts agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	return a.StartInteractive(ctx, actx, opts)
}

func (a *chatAgent) received() []agent.UserMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.UserMessage(nil), a.messages...)
}

func (a *chatAgent) injected() []agent.UserMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.UserMessage(nil), a.enqueued...)
}

type chatConversation struct {
	a    *chatAgent
	actx *agent.Context

	mu        sync.Mutex
	interrupt chan struct{}
	turns     int
}

func (c *chatConversation) Run(ctx context.Context, followup string) (string, error) {
	res, err := c.RunTurn(ctx, agent.UserMessage{Text: followup})
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

func (c *chatConversation) Summarize(context.Context) (*agent.Result, error) {
	c.a.summaries.Add(1)
	return &agent.Result{Title: "Add the chat changes", Description: "Changes made in a chat."}, nil
}

func (c *chatConversation) Close() error { return nil }

func (c *chatConversation) PlanPromptAttachments(_ context.Context, candidates []attachment.File) ([]attachment.File, error) {
	return candidates, nil
}

func (c *chatConversation) RunTurn(ctx context.Context, msg agent.UserMessage) (*agent.TurnResult, error) {
	a := c.a
	a.mu.Lock()
	a.messages = append(a.messages, msg)
	hold, question, onTurn, spend, inTurn := a.hold, a.question, a.onTurn, a.spend, a.inTurn
	a.question = nil
	a.mu.Unlock()
	if inTurn != nil {
		inTurn(ctx, c.actx)
	}

	c.mu.Lock()
	c.turns++
	turn := c.turns
	c.interrupt = make(chan struct{})
	interrupted := c.interrupt
	c.mu.Unlock()
	a.running.Store(true)
	defer func() {
		a.running.Store(false)
		c.mu.Lock()
		c.interrupt = nil
		c.mu.Unlock()
	}()

	if onTurn != nil {
		onTurn(c.actx.WorkingDir, msg)
	} else {
		name := filepath.Join(c.actx.WorkingDir, fmt.Sprintf("turn%d.txt", turn))
		if err := os.WriteFile(name, []byte(msg.Text+"\n"), 0o644); err != nil {
			return nil, err
		}
	}
	c.actx.OnProgress(agent.ProgressToolUse{ToolID: "write_file", ArgumentsJSON: `{}`})

	if spend != nil && c.actx.Cost != nil {
		if tokens := spend(turn); tokens > 0 {
			c.actx.Cost.Recorder().RecordSuccess(spendModel, &spendRecorder{counters: map[string]int{"input_tokens": tokens}})
			c.actx.Cost.CheckBudget()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}

	if hold != nil {
		select {
		case <-hold:
		case <-interrupted:
			return &agent.TurnResult{Outcome: agent.OutcomeInterrupted}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	text := fmt.Sprintf("Done with turn %d.", turn)
	if a.marksFinal {
		c.actx.OnProgress(agent.ProgressTextMessage{Text: text, Final: true})
	}
	if question != nil {
		return &agent.TurnResult{Outcome: agent.OutcomeInputRequested, Text: question.Text, Question: question}, nil
	}
	return &agent.TurnResult{Outcome: agent.OutcomeReply, Text: text}, nil
}

func (c *chatConversation) Enqueue(msg agent.UserMessage) bool {
	if !c.a.running.Load() {
		return false
	}
	c.a.mu.Lock()
	c.a.enqueued = append(c.a.enqueued, msg)
	c.a.mu.Unlock()
	return true
}

func (c *chatConversation) Interrupt() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interrupt == nil {
		return false
	}
	close(c.interrupt)
	c.interrupt = nil
	return true
}

func (c *chatConversation) ExportState() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return []byte(fmt.Sprintf(`{"turns":%d}`, c.turns)), nil
}

// closeTrackingSandbox records whether the run closed its VM.
type closeTrackingSandbox struct {
	*testSandbox
	closed atomic.Bool
}

func (s *closeTrackingSandbox) Close() {
	s.closed.Store(true)
	s.testSandbox.Close()
}

var _ = Describe("Interactive sessions", func() {
	var (
		ctx        context.Context
		svc        *orchestrator.Service
		sessionMgr session.Manager
		chat       *chatAgent
		forgeInst  *mockForge
		tmpDir     string
		bareDir    string
		jobsDir    string
		baseTip    string
		kvarnYML   string
		sandboxes  []*closeTrackingSandbox
		sandboxMu  sync.Mutex
		policy     orchestrator.DispatchPolicy
		// previewStore and previewPolicy turn previews on for the service.
		previewStore  preview.Store
		previewPolicy orchestrator.PreviewPolicy
		// previewVMs makes the factory hand out VMs that can serve preview
		// traffic, and bootOpts records what each boot asked for.
		previewVMs       bool
		bootOpts         []sandbox.Opts
		previewSandboxes []*previewChatSandbox
		// serveGit makes the factory serve each VM's git endpoint on the
		// host, where the commands of a test guest can reach it.
		serveGit   bool
		gitServers []*httptest.Server
	)

	BeforeEach(func() {
		ctx = context.Background()
		chat = &chatAgent{}
		sandboxes = nil
		kvarnYML = "version: 1\n"
		policy = orchestrator.DispatchPolicy{}
		previewStore = nil
		previewPolicy = orchestrator.PreviewPolicy{}
		previewVMs = false
		bootOpts = nil
		previewSandboxes = nil
		serveGit = false
		gitServers = nil
		DeferCleanup(func() {
			sandboxMu.Lock()
			defer sandboxMu.Unlock()
			for _, srv := range gitServers {
				srv.Close()
			}
		})

		var err error
		tmpDir, err = os.MkdirTemp("", "interactive-test-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, tmpDir)
		jobsDir = filepath.Join(tmpDir, "jobs")
		bareDir = filepath.Join(tmpDir, "repo.git")
		gitIn(tmpDir, "init", "--bare", "-b", "main", bareDir)
	})

	// boot seeds the repository with the current kvarnYML and starts the
	// service.
	boot := func() {
		GinkgoHelper()
		seed := filepath.Join(tmpDir, "seed")
		gitIn(tmpDir, "clone", bareDir, seed)
		gitIn(seed, "config", "user.email", "test@test.com")
		gitIn(seed, "config", "user.name", "Test")
		Expect(os.WriteFile(filepath.Join(seed, "hello.txt"), []byte("hello\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(seed, "kvarn.yml"), []byte(kvarnYML), 0o644)).To(Succeed())
		gitIn(seed, "add", "-A")
		gitIn(seed, "commit", "-m", "initial")
		gitIn(seed, "push", "origin", "main")
		baseTip = gitIn(seed, "rev-parse", "HEAD")

		factory := func(_ context.Context, opts sandbox.Opts) (orchestrator.Sandbox, error) {
			wsDir, err := os.MkdirTemp("", "interactive-ws-*")
			if err != nil {
				return nil, err
			}
			if err := shipSource(opts, wsDir); err != nil {
				return nil, err
			}
			proxy := &localRunnerProxy{handler: runner.NewUnprivilegedHandler()}
			resp, err := proxy.CreateSession(context.Background(), &v1.CreateSessionRequest{WorkingDir: wsDir})
			if err != nil {
				return nil, err
			}
			sb := &closeTrackingSandbox{testSandbox: newTestSandbox(proxy, resp.SessionId, wsDir)}
			sandboxMu.Lock()
			sandboxes = append(sandboxes, sb)
			bootOpts = append(bootOpts, opts)
			if serveGit && opts.GitHandler != nil {
				srv := httptest.NewServer(opts.GitHandler)
				gitServers = append(gitServers, srv)
				sb.gitURL = srv.URL + "/repo.git"
			}
			sandboxMu.Unlock()
			if previewVMs {
				psb := &previewChatSandbox{closeTrackingSandbox: sb, procs: &recordingProcesses{closed: &sb.closed}}
				sandboxMu.Lock()
				previewSandboxes = append(previewSandboxes, psb)
				sandboxMu.Unlock()
				return psb, nil
			}
			return sb, nil
		}

		forgeInst = &mockForge{scmImpl: &gitscm.Git{}, pullRequests: map[string]*forge.PullRequestDetails{}}
		sessionMgr = session.NewManager(session.NewMemStore())
		svc = orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			JobsDir:    jobsDir,
			CreateOpts: vm.CreateOpts{},
			ProjectStore: &memProjectStore{projects: map[string]*project.Project{
				"test-project": {Name: "test-project", RepoURL: bareDir, DefaultBranch: "main", Forge: "test-forge"},
			}},
			CredentialStore: &memCredentialStore{creds: map[string]*credential.Credential{
				"test-cred": {Name: "test-cred", Config: map[string]string{"token": "ghp_fake"}},
			}},
			ForgeConfigStore: &memForgeConfigStore{configs: map[string]*forgeconfig.ForgeConfig{
				"test-forge": {Name: "test-forge", Type: "mock", BranchPrefix: "kvarn", Credential: "test-cred"},
			}},
			ForgeTypes:     map[string]forge.Forge{"mock": forgeInst},
			SessionMgr:     sessionMgr,
			Agent:          chat,
			SandboxFactory: factory,
			Dispatch:       policy,
			PreviewStore:   previewStore,
			PreviewPolicy:  previewPolicy,
		})
		DeferCleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			svc.Shutdown(c)
		})
	}

	sessionOf := func(id string) *session.Session {
		GinkgoHelper()
		sess, err := sessionMgr.Get(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		return sess
	}
	stateOf := func(id string) func() session.State {
		return func() session.State {
			sess, err := sessionMgr.Get(ctx, id)
			if err != nil {
				return ""
			}
			return sess.State
		}
	}
	settlesAs := func(id string, state session.State) {
		GinkgoHelper()
		Eventually(stateOf(id), "20s", "20ms").Should(Equal(state))
	}
	events := func(id string) []session.Event {
		GinkgoHelper()
		list, err := sessionMgr.ListEvents(ctx, id, 0, 10000)
		Expect(err).NotTo(HaveOccurred())
		out := make([]session.Event, len(list))
		for i, we := range list {
			out[i] = we.Event
		}
		return out
	}
	turnEnds := func(id string) []session.TurnEvent {
		var out []session.TurnEvent
		for _, e := range events(id) {
			if t, ok := e.(session.TurnEvent); ok && t.Phase == session.TurnEnded {
				out = append(out, t)
			}
		}
		return out
	}
	turnsEnded := func(id string) func() int {
		return func() int { return len(turnEnds(id)) }
	}
	start := func() string {
		GinkgoHelper()
		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{
			Project: "test-project", Prompt: "add a greeting", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		return resp.SessionId
	}
	startIdle := func() string {
		GinkgoHelper()
		id := start()
		settlesAs(id, session.StateAwaitingInput)
		return id
	}
	send := func(id, text, key string) *v1.SendMessageResponse {
		GinkgoHelper()
		resp, err := svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: text, IdempotencyKey: key})
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	submit := func(id string) {
		GinkgoHelper()
		resp, err := svc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.PreviousState).To(Equal(string(session.StateAwaitingInput)))
	}
	liveSandbox := func() *closeTrackingSandbox {
		sandboxMu.Lock()
		defer sandboxMu.Unlock()
		Expect(sandboxes).To(HaveLen(1))
		return sandboxes[0]
	}

	Describe("starting", func() {
		It("runs the prompt as the first turn and then waits for input", func() {
			boot()
			id := startIdle()

			sess := sessionOf(id)
			Expect(sess.Interactive).To(BeTrue())
			Expect(sess.Mode).To(Equal("interactive"))
			Expect(chat.received()).To(HaveLen(1))
			Expect(chat.received()[0].Text).To(ContainSubstring("add a greeting"))

			var started, ended []session.TurnEvent
			var finals []string
			var checkpoints []session.CheckpointEvent
			for _, e := range events(id) {
				switch e := e.(type) {
				case session.TurnEvent:
					if e.Phase == session.TurnStarted {
						started = append(started, e)
					} else {
						ended = append(ended, e)
					}
				case session.AgentMessageEvent:
					if e.Final && e.AgentID == "" {
						finals = append(finals, e.Text)
					}
				case session.CheckpointEvent:
					checkpoints = append(checkpoints, e)
				}
			}
			Expect(started).To(HaveLen(1))
			Expect(started[0].Turn).To(Equal(1))
			Expect(ended).To(HaveLen(1))
			Expect(ended[0].Outcome).To(Equal(session.TurnOutcomeReply))
			Expect(finals).To(Equal([]string{"Done with turn 1."}))
			Expect(checkpoints).To(HaveLen(1))
			Expect(checkpoints[0].ChangedFiles).To(Equal(1))

			info, err := sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.ClonePath).To(Equal(filepath.Join(jobsDir, "interactive", id)))
			Expect(info.BaseCommit).To(Equal(baseTip))
			Expect(info.CheckpointCommit).To(Equal(checkpoints[0].Commit))
			Expect(gitIn(info.ClonePath, "rev-parse", info.CheckpointCommit+"^")).To(Equal(baseTip))

			raw, err := sessionMgr.GetTranscript(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			zr, err := gzip.NewReader(bytes.NewReader(raw))
			Expect(err).NotTo(HaveOccurred())
			data, err := io.ReadAll(zr)
			Expect(err).NotTo(HaveOccurred())
			var stored struct {
				Checkpoint string `json:"checkpoint"`
				State      []byte `json:"state"`
			}
			Expect(json.Unmarshal(data, &stored)).To(Succeed())
			Expect(string(stored.State)).To(Equal(`{"turns":1}`))
			Expect(stored.Checkpoint).To(Equal(info.CheckpointCommit), "the conversation names the checkpoint it belongs to")

			Expect(liveSandbox().closed.Load()).To(BeFalse(), "the VM stays up between turns")
		})

		It("does not report the reply twice when the agent marks it final", func() {
			chat.marksFinal = true
			boot()
			id := startIdle()
			finals := 0
			for _, e := range events(id) {
				if m, ok := e.(session.AgentMessageEvent); ok && m.Final {
					finals++
				}
			}
			Expect(finals).To(Equal(1))
		})

		It("refuses the interactive mode for a one-shot job", func() {
			boot()
			_, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "p", Mode: "interactive"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err.Error()).To(ContainSubstring("interactive"))
		})

		It("runs another mode as a session when asked to", func() {
			boot()
			resp, err := svc.StartJob(ctx, &v1.StartJobRequest{
				Project: "test-project", Prompt: "fix it", Mode: "fix", Interactive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(resp.SessionId, session.StateAwaitingInput)
			Expect(sessionOf(resp.SessionId).Mode).To(Equal("fix"))
		})
	})

	Describe("turns", func() {
		It("starts a turn for a message sent while the session waits", func() {
			boot()
			id := startIdle()

			resp := send(id, "now add a farewell", "")
			Expect(resp.Queued).To(BeFalse())
			Expect(resp.Duplicate).To(BeFalse())
			Expect(resp.Sequence).To(BeNumerically(">", 0))
			Eventually(turnsEnded(id), "10s").Should(Equal(2))
			settlesAs(id, session.StateAwaitingInput)
			Expect(chat.received()[1].Text).To(Equal("now add a farewell"))

			var user []session.UserMessageEvent
			for _, e := range events(id) {
				if m, ok := e.(session.UserMessageEvent); ok {
					user = append(user, m)
				}
			}
			Expect(user).To(HaveLen(1))
			Expect(user[0].Text).To(Equal("now add a farewell"))
		})

		It("gives a message sent during a turn to that turn", func() {
			chat.hold = make(chan struct{})
			boot()
			id := start()
			settlesAs(id, session.StateRunning)
			Eventually(chat.running.Load).Should(BeTrue())

			resp := send(id, "also handle errors", "")
			Expect(resp.Queued).To(BeTrue())
			Expect(chat.injected()).To(HaveLen(1))
			Expect(chat.injected()[0].Text).To(Equal("also handle errors"))

			close(chat.hold)
			settlesAs(id, session.StateAwaitingInput)
			Expect(chat.received()).To(HaveLen(1), "the message did not start a turn of its own")
		})

		It("records a question as input requested", func() {
			chat.question = &agent.Question{Text: "Which language?", Choices: []string{"Go", "Rust"}}
			boot()
			id := startIdle()

			var asked []session.InputRequestedEvent
			for _, e := range events(id) {
				if q, ok := e.(session.InputRequestedEvent); ok {
					asked = append(asked, q)
				}
			}
			Expect(asked).To(HaveLen(1))
			Expect(asked[0].Turn).To(Equal(1))
			Expect(asked[0].Question).To(Equal("Which language?"))
			Expect(asked[0].Choices).To(Equal([]string{"Go", "Rust"}))
			Expect(turnEnds(id)[0].Outcome).To(Equal(session.TurnOutcomeInputRequested))
		})

		It("interrupts a running turn and keeps the session", func() {
			chat.hold = make(chan struct{})
			boot()
			id := start()
			Eventually(chat.running.Load, "10s").Should(BeTrue())

			resp, err := svc.InterruptSession(ctx, &v1.InterruptSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.PreviousState).To(Equal(string(session.StateRunning)))
			settlesAs(id, session.StateAwaitingInput)
			Expect(turnEnds(id)[0].Outcome).To(Equal(session.TurnOutcomeInterrupted))

			_, err = svc.InterruptSession(ctx, &v1.InterruptSessionRequest{SessionId: id})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		})

		It("records a message once for one idempotency key", func() {
			boot()
			id := startIdle()

			first := send(id, "again", "msg-1")
			Eventually(turnsEnded(id), "10s").Should(Equal(2))
			settlesAs(id, session.StateAwaitingInput)
			second := send(id, "again", "msg-1")
			Expect(second.Duplicate).To(BeTrue())
			Expect(second.Sequence).To(Equal(first.Sequence))
			Consistently(func() int { return len(chat.received()) }, "300ms").Should(Equal(2))
		})

		It("puts files sent with a message into it and lists them", func() {
			boot()
			id := startIdle()
			_, err := svc.SendMessage(ctx, &v1.SendMessageRequest{
				SessionId: id, Text: "use this",
				Attachments: []*v1.Attachment{{
					Name: "notes.txt", Data: []byte("abc"),
					Delivery: v1.AttachmentDelivery_ATTACHMENT_DELIVERY_PROMPT,
				}},
			})
			Expect(err).NotTo(HaveOccurred())
			Eventually(turnsEnded(id), "10s").Should(Equal(2))
			msg := chat.received()[1]
			Expect(msg.Text).To(ContainSubstring("use this"))
			Expect(msg.Text).To(ContainSubstring("notes.txt"))
			Expect(msg.Attachments).To(HaveLen(1))
			Expect(msg.Attachments[0].Data).To(Equal([]byte("abc")))
		})
	})

	Describe("the diff", func() {
		It("is the work from the base commit to the newest checkpoint", func() {
			boot()
			id := startIdle()

			resp, err := svc.GetSessionDiff(ctx, &v1.GetSessionDiffRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.BaseCommit).To(Equal(baseTip))
			Expect(resp.CheckpointCommit).NotTo(Equal(baseTip))
			Expect(resp.ChangedPaths).To(ConsistOf("turn1.txt"))
			Expect(resp.Diff).To(ContainSubstring("+++ b/turn1.txt"))
			Expect(resp.Truncated).To(BeFalse())

			short, err := svc.GetSessionDiff(ctx, &v1.GetSessionDiffRequest{SessionId: id, MaxBytes: 10})
			Expect(err).NotTo(HaveOccurred())
			Expect(short.Truncated).To(BeTrue())
			Expect(short.Diff).To(HaveLen(10))
			Expect(short.ChangedPaths).To(ConsistOf("turn1.txt"))
		})

		It("leaves out a file a later turn changed back", func() {
			chat.onTurn = func(dir string, msg agent.UserMessage) {
				if strings.Contains(msg.Text, "revert") {
					_ = os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello\n"), 0o644)
					return
				}
				_ = os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("changed\n"), 0o644)
			}
			boot()
			id := startIdle()
			send(id, "revert it", "")
			Eventually(turnsEnded(id), "10s").Should(Equal(2))
			settlesAs(id, session.StateAwaitingInput)

			resp, err := svc.GetSessionDiff(ctx, &v1.GetSessionDiffRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.ChangedPaths).To(BeEmpty())
		})
	})

	Describe("submitting", func() {
		branchCommits := func(branch string) []string {
			GinkgoHelper()
			out := gitIn(bareDir, "rev-list", "refs/heads/"+branch, "^"+baseTip)
			if out == "" {
				return nil
			}
			return strings.Split(out, "\n")
		}
		prBranch := func() string {
			GinkgoHelper()
			out := gitIn(bareDir, "for-each-ref", "--format=%(refname:short)", "refs/heads/kvarn")
			Expect(out).NotTo(BeEmpty())
			return strings.Split(out, "\n")[0]
		}

		It("opens a pull request with one commit and keeps the session open", func() {
			boot()
			id := startIdle()
			send(id, "one more", "")
			Eventually(turnsEnded(id), "10s").Should(Equal(2))
			settlesAs(id, session.StateAwaitingInput)

			submit(id)
			Eventually(func() string { return sessionOf(id).PullRequestURL }, "20s").
				Should(Equal("https://github.com/test/repo/pull/1"))
			settlesAs(id, session.StateAwaitingInput)
			Eventually(func() string { return sessionOf(id).Message }, "10s").Should(ContainSubstring("Submitted"))

			branch := prBranch()
			commits := branchCommits(branch)
			Expect(commits).To(HaveLen(1), "the turns are squashed into one commit")
			Expect(gitIn(bareDir, "rev-parse", commits[0]+"^")).To(Equal(baseTip))
			Expect(gitIn(bareDir, "log", "-1", "--format=%s", commits[0])).To(Equal("Add the chat changes"))
			Expect(gitIn(bareDir, "ls-tree", "--name-only", commits[0])).To(ContainSubstring("turn2.txt"))
			Expect(forgeInst.prCalls).To(Equal(1))

			Expect(liveSandbox().closed.Load()).To(BeFalse(), "the VM stays up after a submit")
			info, err := sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.ClonePath).To(BeADirectory(), "the host clone survives the delivery")
			Expect(gitIn(info.ClonePath, "rev-parse", "refs/kvarn/submitted")).To(Equal(commits[0]))
		})

		It("adds a follow-up commit on the next submit", func() {
			boot()
			id := startIdle()
			submit(id)
			Eventually(func() string { return sessionOf(id).Message }, "20s").Should(ContainSubstring("Submitted"))
			settlesAs(id, session.StateAwaitingInput)

			branch := prBranch()
			first := branchCommits(branch)
			Expect(first).To(HaveLen(1))
			forgeInst.mu.Lock()
			forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
				Ref: "1", State: "open", HeadBranch: branch, HeadSHA: first[0], BaseBranch: "main",
				URL: "https://github.com/test/repo/pull/1",
			}
			forgeInst.mu.Unlock()

			// The first submit can run a turn of its own (the reminder to
			// commit), so the turn of the new message is counted from the
			// turns that ended before it. Until that turn ends, the message
			// keeps the session busy and a submit is refused.
			before := len(turnEnds(id))
			send(id, "second change", "")
			Eventually(turnsEnded(id), "10s").Should(Equal(before + 1))
			settlesAs(id, session.StateAwaitingInput)
			submit(id)
			Eventually(func() []string { return branchCommits(branch) }, "20s").Should(HaveLen(2))
			settlesAs(id, session.StateAwaitingInput)

			commits := branchCommits(branch)
			Expect(gitIn(bareDir, "rev-parse", commits[0]+"^")).To(Equal(first[0]))
			Expect(forgeInst.prCalls).To(Equal(1), "no second pull request")
			secondFile := fmt.Sprintf("turn%d.txt", before+1)
			Expect(gitIn(bareDir, "ls-tree", "--name-only", first[0])).NotTo(ContainSubstring(secondFile))
			Expect(gitIn(bareDir, "ls-tree", "--name-only", commits[0])).To(ContainSubstring(secondFile))
		})

		It("keeps a message sent while a delivery retries for the next submit", func() {
			DeferCleanup(orchestrator.SetDeliveryBackoffForTest(time.Second))
			boot()
			forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
			id := startIdle()
			submit(id)
			Eventually(func() string { return sessionOf(id).Message }, "20s").Should(ContainSubstring("retrying"))
			send(id, "a later request", "")
			comments := func() []string {
				forgeInst.mu.Lock()
				defer forgeInst.mu.Unlock()
				return append([]string(nil), forgeInst.comments...)
			}
			Eventually(comments, "20s").Should(HaveLen(1))
			Expect(comments()[0]).To(ContainSubstring("add a greeting"))
			// The job prompt, the reminder to commit before the submit, and
			// the later request.
			Eventually(turnsEnded(id), "10s").Should(Equal(3))
			settlesAs(id, session.StateAwaitingInput)

			branch := prBranch()
			forgeInst.mu.Lock()
			forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
				Ref: "1", State: "open", HeadBranch: branch, HeadSHA: branchCommits(branch)[0], BaseBranch: "main",
				URL: "https://github.com/test/repo/pull/1",
			}
			forgeInst.mu.Unlock()
			Eventually(func() error {
				_, err := svc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
				return err
			}, "10s", "50ms").Should(Succeed())
			Eventually(comments, "20s").Should(HaveLen(2))
			Expect(comments()[1]).To(ContainSubstring("a later request"))
			Expect(comments()[1]).NotTo(ContainSubstring("add a greeting"), "the first submit carried the job prompt")
		})

		It("says so when there is nothing new to submit", func() {
			boot()
			id := startIdle()
			submit(id)
			Eventually(func() string { return sessionOf(id).Message }, "20s").Should(ContainSubstring("Submitted"))
			settlesAs(id, session.StateAwaitingInput)
			submit(id)
			Eventually(func() string { return sessionOf(id).Message }, "10s").Should(Equal("Nothing new to submit"))
			Expect(forgeInst.prCalls).To(Equal(1))
		})

		It("refuses a submit while a turn runs", func() {
			chat.hold = make(chan struct{})
			boot()
			id := start()
			Eventually(chat.running.Load, "10s").Should(BeTrue())
			_, err := svc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			close(chat.hold)
		})

		It("gives a validation failure back to the agent before it delivers", func() {
			kvarnYML = "version: 1\nvalidation:\n  required:\n    - name: Fixed\n      run: test -f fixed.txt\n"
			chat.onTurn = func(dir string, msg agent.UserMessage) {
				if strings.Contains(msg.Text, "Required validation steps failed") {
					_ = os.WriteFile(filepath.Join(dir, "fixed.txt"), []byte("ok\n"), 0o644)
					return
				}
				_ = os.WriteFile(filepath.Join(dir, "work.txt"), []byte("work\n"), 0o644)
			}
			boot()
			id := startIdle()
			submit(id)
			Eventually(func() string { return sessionOf(id).Message }, "20s").Should(ContainSubstring("Submitted"))
			settlesAs(id, session.StateAwaitingInput)

			// The job prompt, the reminder to commit and the fix.
			Expect(turnEnds(id)).To(HaveLen(3), "the fix ran as a turn")
			commits := branchCommits(prBranch())
			Expect(commits).To(HaveLen(1))
			Expect(gitIn(bareDir, "ls-tree", "--name-only", commits[0])).To(ContainSubstring("fixed.txt"))
		})

		It("reports a validation that still fails and does not deliver", func() {
			kvarnYML = "version: 1\nvalidation:\n  required:\n    - name: Never\n      run: exit 1\n"
			boot()
			id := startIdle()
			submit(id)
			Eventually(func() string { return sessionOf(id).Message }, "20s").Should(ContainSubstring("required validation steps failed"))
			settlesAs(id, session.StateAwaitingInput)
			Expect(forgeInst.prCalls).To(BeZero())
		})
	})

	Describe("previews", func() {
		const previewYML = `version: 1
preview:
  interactive:
    enabled: true
  sites:
    web:
      port: 3000
      session_host: "build-{session}.{domain}"
  serve:
    - name: web
      run: npm start
  ready:
    - name: up
      run: "true"
`
		BeforeEach(func() {
			previewStore = preview.NewMemStore()
			previewPolicy = orchestrator.PreviewPolicy{Domain: "preview.example.com"}
			kvarnYML = previewYML
		})

		startWith := func(choice v1.InteractivePreview) (string, error) {
			resp, err := svc.StartJob(ctx, &v1.StartJobRequest{
				Project: "test-project", Prompt: "add a greeting", Interactive: true,
				InteractivePreview: choice,
			})
			if err != nil {
				return "", err
			}
			return resp.SessionId, nil
		}
		previewEvents := func(id string) func() []session.PreviewEventState {
			return func() []session.PreviewEventState {
				var out []session.PreviewEventState
				for _, e := range events(id) {
					if pe, ok := e.(session.PreviewEvent); ok {
						out = append(out, pe.State)
					}
				}
				return out
			}
		}
		lastPreviewVM := func() *previewChatSandbox {
			sandboxMu.Lock()
			defer sandboxMu.Unlock()
			Expect(previewSandboxes).NotTo(BeEmpty())
			return previewSandboxes[len(previewSandboxes)-1]
		}
		lastBoot := func() sandbox.Opts {
			sandboxMu.Lock()
			defer sandboxMu.Unlock()
			Expect(bootOpts).NotTo(BeEmpty())
			return bootOpts[len(bootOpts)-1]
		}

		It("serves a preview from the chat's VM when kvarn.yml turns it on", func() {
			previewVMs = true
			boot()
			id := startIdle()

			Expect(lastBoot().Preview).To(BeTrue())
			sess := sessionOf(id)
			Expect(sess.PreviewDecision).To(Equal(session.PreviewOn))
			Expect(sess.PreviewLabel).To(MatchRegexp(`^[a-z0-9]{8}$`))

			host := "build-" + sess.PreviewLabel + ".preview.example.com"
			Eventually(func() preview.State {
				p, err := previewStore.FindByHost(ctx, host)
				if err != nil {
					return ""
				}
				return p.State
			}, "10s").Should(Equal(preview.StateRunning))
			p, err := previewStore.FindByHost(ctx, host)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.InteractiveSessionID).To(Equal(id))
			Eventually(previewEvents(id), "10s").Should(Equal(
				[]session.PreviewEventState{session.PreviewStarting, session.PreviewReady}))

			var ready session.PreviewEvent
			for _, e := range events(id) {
				if pe, ok := e.(session.PreviewEvent); ok && pe.State == session.PreviewReady {
					ready = pe
				}
			}
			Expect(ready.Sites).To(ConsistOf(session.PreviewSite{Name: "web", URL: "https://" + host}))

			_, err = svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateCompleted)
			_, err = previewStore.FindByHost(ctx, host)
			Expect(err).To(MatchError(preview.ErrNotFound))
			Expect(previewEvents(id)()).To(HaveExactElements(
				session.PreviewStarting, session.PreviewReady, session.PreviewStopped))
		})

		It("stops the serve steps before the chat's VM closes", func() {
			previewVMs = true
			boot()
			id := startIdle()
			Eventually(previewEvents(id), "10s").Should(ContainElement(session.PreviewReady))
			vm := lastPreviewVM()
			Expect(vm.procs.started()).To(HaveLen(1))

			_, err := svc.CancelJob(ctx, &v1.CancelJobRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateCancelled)
			Expect(vm.procs.stopped()).To(Equal(vm.procs.started()))
			Expect(vm.procs.stoppedBeforeClose()).To(BeTrue())
		})

		It("keeps the chat going when the preview cannot start", func() {
			boot()
			id := startIdle()

			Expect(lastBoot().Preview).To(BeTrue())
			Eventually(previewEvents(id), "10s").Should(Equal(
				[]session.PreviewEventState{session.PreviewStarting, session.PreviewFailed}))
			p, err := previewStore.Get(ctx, preview.SessionPreviewID(id))
			Expect(err).NotTo(HaveOccurred())
			Expect(p.State).To(Equal(preview.StateFailed))

			send(id, "go on", "k1")
			Eventually(turnsEnded(id), "10s").Should(Equal(2))
		})

		It("does not serve one when the chat asks for none", func() {
			boot()
			id, err := startWith(v1.InteractivePreview_INTERACTIVE_PREVIEW_OFF)
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateAwaitingInput)

			Expect(lastBoot().Preview).To(BeFalse())
			Expect(sessionOf(id).PreviewDecision).To(Equal(session.PreviewOff))
			Expect(previewEvents(id)()).To(BeEmpty())
			_, err = previewStore.Get(ctx, preview.SessionPreviewID(id))
			Expect(err).To(MatchError(preview.ErrNotFound))
		})

		It("does not serve one by default when kvarn.yml leaves chat previews off", func() {
			kvarnYML = strings.Replace(previewYML, "enabled: true", "enabled: false", 1)
			boot()
			id := startIdle()

			Expect(lastBoot().Preview).To(BeFalse())
			Expect(sessionOf(id).PreviewDecision).To(Equal(session.PreviewOff))
		})

		It("serves one on request when kvarn.yml leaves the default off", func() {
			kvarnYML = strings.Replace(previewYML, "enabled: true", "enabled: false", 1)
			boot()
			id, err := startWith(v1.InteractivePreview_INTERACTIVE_PREVIEW_ON)
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateAwaitingInput)

			Expect(lastBoot().Preview).To(BeTrue())
			Expect(sessionOf(id).PreviewDecision).To(Equal(session.PreviewOn))
		})

		It("refuses a request for a preview on a host without a preview domain", func() {
			previewStore, previewPolicy = nil, orchestrator.PreviewPolicy{}
			boot()
			_, err := startWith(v1.InteractivePreview_INTERACTIVE_PREVIEW_ON)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		})

		It("refuses a preview request for a session that is not a chat", func() {
			boot()
			_, err := svc.StartJob(ctx, &v1.StartJobRequest{
				Project: "test-project", Prompt: "p",
				InteractivePreview: v1.InteractivePreview_INTERACTIVE_PREVIEW_ON,
			})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})

		It("fails a chat that asks for a preview its kvarn.yml does not declare", func() {
			kvarnYML = "version: 1\n"
			boot()
			id, err := startWith(v1.InteractivePreview_INTERACTIVE_PREVIEW_ON)
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateFailed)
			Expect(sessionOf(id).Error).To(ContainSubstring("declares no preview sites"))
		})
	})

	Describe("closing", func() {
		It("ends a session and removes its work", func() {
			boot()
			id := startIdle()
			info, err := sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).NotTo(HaveOccurred())

			resp, err := svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id, Reason: "done for today"})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.PreviousState).To(Equal(string(session.StateAwaitingInput)))
			settlesAs(id, session.StateCompleted)
			Expect(sessionOf(id).Message).To(Equal("done for today"))
			Eventually(liveSandbox().closed.Load).Should(BeTrue())
			Expect(info.ClonePath).NotTo(BeAnExistingFile())
			_, err = sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).To(MatchError(session.ErrSuspendInfoNotFound))
		})

		It("cancels a session during a turn", func() {
			chat.hold = make(chan struct{})
			boot()
			id := start()
			Eventually(chat.running.Load, "10s").Should(BeTrue())

			_, err := svc.CancelJob(ctx, &v1.CancelJobRequest{SessionId: id, Reason: "wrong repo"})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateCancelled)
			Eventually(liveSandbox().closed.Load).Should(BeTrue())
			Expect(filepath.Join(jobsDir, "interactive", id)).NotTo(BeAnExistingFile())
		})

		It("cancels a session that has no run on this orchestrator", func() {
			boot()
			sess, err := sessionMgr.Create(ctx, session.CreateParams{
				ProjectName: "test-project", Prompt: "p", Mode: "interactive", Interactive: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(sessionMgr.UpdateState(ctx, sess.ID, session.StateSuspended, "Suspended")).To(Succeed())
			clone := filepath.Join(tmpDir, "orphan-clone")
			snap := filepath.Join(tmpDir, "orphan-snapshot")
			Expect(os.MkdirAll(clone, 0o700)).To(Succeed())
			Expect(os.MkdirAll(snap, 0o700)).To(Succeed())
			Expect(sessionMgr.SaveSuspendInfo(ctx, &session.SuspendInfo{
				SessionID: sess.ID, ClonePath: clone, SnapshotDir: snap, BaseCommit: baseTip,
			})).To(Succeed())

			_, err = svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: sess.ID, Text: "hi"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))

			resp, err := svc.CancelJob(ctx, &v1.CancelJobRequest{SessionId: sess.ID})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.PreviousState).To(Equal(string(session.StateSuspended)))
			Expect(stateOf(sess.ID)()).To(Equal(session.StateCancelled))
			Expect(clone).NotTo(BeAnExistingFile())
			Expect(snap).NotTo(BeAnExistingFile())
		})
	})

	Describe("git", func() {
		// pushTo commits a file on branch in the seed repository and pushes
		// it to the forge. It returns the new tip.
		pushTo := func(branch, file string) string {
			GinkgoHelper()
			seed := filepath.Join(tmpDir, "seed")
			gitIn(seed, "checkout", "-q", "-B", branch, "origin/main")
			Expect(os.WriteFile(filepath.Join(seed, file), []byte(file+"\n"), 0o644)).To(Succeed())
			gitIn(seed, "add", file)
			gitIn(seed, "commit", "-q", "-m", "chore: Add "+file)
			gitIn(seed, "push", "-q", "origin", branch)
			return gitIn(seed, "rev-parse", "HEAD")
		}

		It("points the guest's origin at the chat's git endpoint and tells the agent about it", func() {
			serveGit = true
			DeferCleanup(orchestrator.SetGitRefreshIntervalForTest(0))
			var mu sync.Mutex
			var chatGit *agent.GitWork
			chat.inTurn = func(_ context.Context, actx *agent.Context) {
				mu.Lock()
				defer mu.Unlock()
				chatGit = actx.GitWork
			}
			boot()
			otherTip := pushTo("other", "other.txt")

			id := startIdle()
			Expect(bootOpts).To(HaveLen(1))
			Expect(bootOpts[0].GitHandler).NotTo(BeNil())
			ws := liveSandbox().workingDir
			Expect(gitIn(ws, "rev-parse", "refs/remotes/origin/main")).To(Equal(baseTip),
				"the guest has origin/main from the first turn")
			Expect(gitIn(ws, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")).
				NotTo(ContainSubstring("other"), "a branch that is not allowed is not served")
			info, err := sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(gitIn(info.ClonePath, "for-each-ref", "--format=%(objectname)", "refs/namespaces/")).
				NotTo(ContainSubstring(otherTip))

			mu.Lock()
			Expect(chatGit).NotTo(BeNil())
			Expect(chatGit.BaseBranch).To(Equal("main"))
			Expect(chatGit.HeadBranch).To(BeEmpty())
			Expect(chatGit.RecentCommits).To(Equal([]string{"initial"}))
			mu.Unlock()

			// A commit on the base branch reaches the guest with its next fetch.
			newTip := pushTo("main", "later.txt")
			chat.onTurn = func(workDir string, _ agent.UserMessage) {
				// The assertion below reports a failed fetch.
				_ = exec.Command("git", "-C", workDir, "fetch", "-q", "origin").Run()
			}
			send(id, "merge the base branch", "")
			Eventually(turnsEnded(id), "20s").Should(Equal(2))
			Expect(gitIn(ws, "rev-parse", "refs/remotes/origin/main")).To(Equal(newTip))
		})

		It("gives a one-shot job that writes changes a git endpoint and its git context", func() {
			boot()
			resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "batch work"})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(resp.SessionId, session.StateCompleted)

			Expect(bootOpts).To(HaveLen(1))
			Expect(bootOpts[0].GitHandler).NotTo(BeNil())
			Expect(chat.batchContext()).NotTo(BeNil())
			gw := chat.batchContext().GitWork
			Expect(gw).NotTo(BeNil())
			Expect(gw.BaseBranch).To(Equal("main"))
			Expect(gw.HeadBranch).To(BeEmpty())
			Expect(gw.RecentCommits).To(Equal([]string{"initial"}))
		})

		It("gives a read-only one-shot job no git endpoint and no git context", func() {
			boot()
			resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "look around", Mode: "research"})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(resp.SessionId, session.StateCompleted)

			Expect(bootOpts).To(HaveLen(1))
			Expect(bootOpts[0].GitHandler).To(BeNil())
			Expect(chat.batchContext()).NotTo(BeNil())
			Expect(chat.batchContext().GitWork).To(BeNil())
		})
	})

	Describe("capacity", func() {
		It("does not hold a pipeline place while it waits for input", func() {
			policy = orchestrator.DispatchPolicy{MaxDispatched: 1, Interval: 50 * time.Millisecond}
			boot()
			id := startIdle()

			resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "batch work"})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(resp.SessionId, session.StateCompleted)
			Expect(stateOf(id)()).To(Equal(session.StateAwaitingInput))
		})
	})
})

// previewChatSandbox is a chat VM that can serve preview traffic. Its serve
// steps never run: the process supervisor only records them.
type previewChatSandbox struct {
	*closeTrackingSandbox
	procs *recordingProcesses
}

func (s *previewChatSandbox) DialGuest(context.Context, uint16) (net.Conn, error) {
	return nil, errors.New("no guest network in this spec")
}
func (s *previewChatSandbox) CanDialGuest() bool               { return true }
func (s *previewChatSandbox) Processes() sandbox.ProcessRunner { return s.procs }
func (s *previewChatSandbox) BareRunner() sandbox.RunnerProxy  { return nil }

// recordingProcesses records the processes started and stopped, and whether
// each stop came while the VM was still open.
type recordingProcesses struct {
	closed *atomic.Bool

	mu          sync.Mutex
	starts      []string
	stops       []string
	stopsClosed bool
}

func (p *recordingProcesses) StartProcess(_ context.Context, req *v1.StartProcessRequest, _ sandbox.OutputCallback, _ sandbox.ProcessExitCallback) (*v1.StartProcessResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts = append(p.starts, req.ProcessId)
	return &v1.StartProcessResponse{}, nil
}

func (p *recordingProcesses) StopProcess(_ context.Context, req *v1.StopProcessRequest) (*v1.StopProcessResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stops = append(p.stops, req.ProcessId)
	if p.closed.Load() {
		p.stopsClosed = true
	}
	return &v1.StopProcessResponse{}, nil
}

func (p *recordingProcesses) ListProcesses(context.Context, *v1.ListProcessesRequest) (*v1.ListProcessesResponse, error) {
	return &v1.ListProcessesResponse{}, nil
}

func (p *recordingProcesses) started() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.starts...)
}

func (p *recordingProcesses) stopped() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.stops...)
}

func (p *recordingProcesses) stoppedBeforeClose() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.stops) > 0 && !p.stopsClosed
}
