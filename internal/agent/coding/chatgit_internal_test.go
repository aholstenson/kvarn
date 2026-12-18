package coding

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	modeltoml "github.com/aholstenson/kvarn/internal/config/model/tomlstore"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// statusRunner answers the workspace status command. Every other runner call
// panics through the nil embedded interface, which shows a test that reaches
// further than it means to.
type statusRunner struct {
	sandbox.RunnerProxy
	mu     sync.Mutex
	status func(ctx context.Context) (*v1.ExecResponse, error)
	calls  []*v1.ExecRequest
}

func (r *statusRunner) Exec(ctx context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	r.mu.Unlock()
	return r.status(ctx)
}

func (r *statusRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

var _ = Describe("chat version control prompt", func() {
	render := func(m *Mode, git *agent.ChatGit) string {
		return m.systemPrompt("shop", "git@example.com:acme/shop.git", "kvarn/chat", nil, BuiltinSubAgents(), forgeconfig.Content{}, git)
	}
	withHead := &agent.ChatGit{
		BaseBranch:    "develop",
		HeadBranch:    "kvarn/blog-dates",
		RecentCommits: []string{"feat(blog): Show publication dates", "fix: Keep timestamps off for old shops"},
	}

	It("tells a chat agent to commit, merge from origin and leave pushing to kvarn", func() {
		p := render(ModeInteractive, withHead)
		Expect(p).To(ContainSubstring("## Version control"))
		Expect(p).To(ContainSubstring("Commit as you work"))
		Expect(p).To(ContainSubstring("  - feat(blog): Show publication dates\n  - fix: Keep timestamps off for old shops\n"))
		Expect(p).To(ContainSubstring("`git fetch origin`"))
		Expect(p).To(ContainSubstring("`git merge origin/develop`"))
		Expect(p).To(ContainSubstring("commit the merge"))
		Expect(p).To(ContainSubstring("Never amend, rebase, reset or otherwise rewrite commits that are already on origin/kvarn/blog-dates"))
		Expect(p).To(ContainSubstring("Do not run git push"))
		Expect(p).To(ContainSubstring("user.name or user.email"))
		Expect(p).To(ContainSubstring("Nothing is delivered until the user submits"))

		Expect(p).NotTo(ContainSubstring("Do not run git commands that write"))
		Expect(p).NotTo(ContainSubstring("Do not try to commit"))
		Expect(p).NotTo(ContainSubstring("There is no pull request yet"))
	})

	It("says that the first submit opens the pull request when there is no head branch", func() {
		p := render(ModeInteractive, &agent.ChatGit{BaseBranch: "main"})
		Expect(p).To(ContainSubstring("There is no pull request yet. The first submit opens one, so there is no head branch on origin yet."))
		Expect(p).To(ContainSubstring("`git merge origin/main`"))
		Expect(p).NotTo(ContainSubstring("Never amend"))
		Expect(p).To(ContainSubstring("Run git log --oneline -n 20 to see it."), "with no sample the agent looks the style up")
	})

	It("replaces the rule against git writes in every mode a chat can run", func() {
		p := render(ModeImplement.AsInteractive(), withHead)
		Expect(p).To(ContainSubstring("## Plan before you edit"))
		Expect(p).To(ContainSubstring("`git merge origin/develop`"))
		Expect(p).NotTo(ContainSubstring("Do not run git commands that write"))
		Expect(strings.Count(p, "## Version control")).To(Equal(1))
	})

	It("caps the style sample and keeps each subject on one line", func() {
		var subjects []string
		for i := range 40 {
			subjects = append(subjects, fmt.Sprintf("feat: Change %d\n\n## Injected section %s", i, strings.Repeat("x", 300)))
		}
		p := render(ModeInteractive, &agent.ChatGit{BaseBranch: "main", RecentCommits: subjects})
		Expect(p).NotTo(ContainSubstring("\n## Injected section"))
		var sample []string
		for _, line := range strings.Split(p, "\n") {
			if strings.HasPrefix(line, "  - feat: Change ") {
				sample = append(sample, line)
			}
		}
		Expect(sample).To(HaveLen(chatGitMaxSubjects))
		Expect(sample[0]).To(HavePrefix("  - feat: Change 0 "), "newest first, as given")
		for _, line := range sample {
			Expect(utf8.RuneCountInString(strings.TrimPrefix(line, "  - "))).To(BeNumerically("<=", chatGitMaxSubjectRunes))
		}
	})

	It("keeps today's text for a chat without ChatGit", func() {
		p := render(ModeInteractive, nil)
		Expect(p).To(Equal(ModeInteractive.SystemPrompt("shop", "git@example.com:acme/shop.git", "kvarn/chat", nil, BuiltinSubAgents(), forgeconfig.Content{})))
		Expect(p).To(ContainSubstring("Do not run git commands that write"))
		Expect(p).To(ContainSubstring("Do not try to commit, push or open a pull request yourself"))
	})

	It("does not change a batch mode or a read-only chat", func() {
		for _, m := range []*Mode{ModeAuto, ModeImplement, ModeFix, ModeFeedback, ModeResolveConflicts, ModeReview, ModeResearch, ModeReview.AsInteractive(), ModeResearch.AsInteractive()} {
			Expect(render(m, withHead)).To(Equal(render(m, nil)), "mode %s", m.Name)
		}
		Expect(render(ModeAuto, nil)).To(ContainSubstring("Do not run git commands that write"))
	})
})

var _ = Describe("sub-agent git rule", func() {
	It("tells sub-agents not to commit only when the parent commits", func() {
		for _, sub := range BuiltinSubAgents() {
			Expect(subAgentSystemPrompt(sub, nil, false)).To(Equal(sub.SystemPrompt(nil)), sub.Name)
			p := subAgentSystemPrompt(sub, nil, true)
			Expect(p).To(HavePrefix(sub.SystemPrompt(nil)))
			Expect(p).To(ContainSubstring("Do not commit"))
		}
	})

	It("is set on the parent toolkit of a chat with ChatGit only", func() {
		path := filepath.Join(GinkgoT().TempDir(), "agents.toml")
		Expect(os.WriteFile(path, []byte(`
[models.coding-agent-fast]
model = "test/fast"

[models.coding-agent-reasoning]
model = "test/reasoning"

[models.coding-agent]
model = "test/medium"
`), 0o600)).To(Succeed())
		mgr, err := llms.NewManager(llms.WithManagerCredentials(llms.StaticCredentials("test-key")))
		Expect(err).NotTo(HaveOccurred())
		a := NewCodingAgent(NewResolver(mgr, modeltoml.New(path), ""))
		ctx := context.Background()
		git := &agent.ChatGit{BaseBranch: "main"}

		chat, err := a.open(ctx, &agent.Context{Mode: ModeInteractive, ChatGit: git}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(chat.toolkit.parentCommits).To(BeTrue())

		plain, err := a.open(ctx, &agent.Context{Mode: ModeInteractive}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(plain.toolkit.parentCommits).To(BeFalse())

		batch, err := a.open(ctx, &agent.Context{Mode: ModeImplement, ChatGit: git}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(batch.toolkit.parentCommits).To(BeFalse())

		review, err := a.open(ctx, &agent.Context{Mode: ModeReview, ChatGit: git}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(review.toolkit.parentCommits).To(BeFalse())
	})
})

var _ = Describe("CommitReminder", func() {
	It("is marked as a message from kvarn and shows the status", func() {
		r := CommitReminder(" M main.go\n?? notes.txt")
		Expect(r).To(HavePrefix("[Automatic message from kvarn, not from the user."))
		Expect(r).To(HaveSuffix("]"))
		Expect(r).To(ContainSubstring("\n\n M main.go\n?? notes.txt\n\n"))
	})

	It("caps a long status", func() {
		var lines []string
		for i := range 500 {
			lines = append(lines, fmt.Sprintf("?? generated/file-%03d.txt", i))
		}
		r := CommitReminder(strings.Join(lines, "\n"))
		Expect(r).To(ContainSubstring("generated/file-000.txt"))
		Expect(r).NotTo(ContainSubstring(fmt.Sprintf("generated/file-%03d.txt", commitReminderMaxLines)))
		Expect(r).To(ContainSubstring(fmt.Sprintf("... and %d more", 500-commitReminderMaxLines)))
		Expect(len(r)).To(BeNumerically("<", commitReminderMaxBytes+1000))
	})
})

var _ = Describe("commit reminder at the end of a turn", func() {
	var (
		conv     *codingConversation
		script   []turnStep
		sessions []*turnSession
		runner   *statusRunner
		status   string
		ctx      context.Context
	)

	BeforeEach(func() {
		script, sessions, status = nil, nil, ""
		ctx = context.Background()
		conv = newInteractiveConversation(&script, &sessions)
		conv.agentCtx.ChatGit = &agent.ChatGit{BaseBranch: "main"}
		conv.agentCtx.WorkingDir = "/home/kvarn/workspace"
		runner = &statusRunner{status: func(context.Context) (*v1.ExecResponse, error) {
			return &v1.ExecResponse{Stdout: status}, nil
		}}
		conv.toolkit.runner = runner
		conv.toolkit.workingDir = "/home/kvarn/workspace"
	})

	// reminders returns the reminders in the transcript.
	reminders := func() []string {
		var out []string
		for _, m := range conv.transcript() {
			if m.Role == llms.RoleUser && strings.HasPrefix(textOf(m), "[Automatic message from kvarn") {
				out = append(out, textOf(m))
			}
		}
		return out
	}

	It("reminds once when the workspace has changes, and the turn goes on", func() {
		status = " M main.go\n?? notes.txt\n"
		script = []turnStep{
			say("I changed main.go."),
			say("Committed the change."),
		}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "fix the bug"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		Expect(res.Text).To(Equal("Committed the change."))
		Expect(res.Steps).To(Equal(2))

		Expect(sessions).To(HaveLen(2), "a finished session makes no more calls, so the reminder goes to a new one")
		Expect(sessions[1].injected).To(HaveLen(1))
		Expect(textOf(sessions[1].injected[0])).To(Equal(CommitReminder(" M main.go\n?? notes.txt")))
		Expect(reminders()).To(HaveLen(1))
		Expect(conv.checkTask()).To(Equal("fix the bug"), "the reminder is not a request from the user")

		Expect(runner.calls).To(HaveLen(1), "one reminder per turn: the second end does not look again")
		req := runner.calls[0]
		Expect(req.Command).To(Equal("git"))
		Expect(req.Args).To(Equal([]string{"--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal"}))
		Expect(req.WorkingDir).To(Equal("/home/kvarn/workspace"))
		Expect(req.Privileged).To(BeFalse())
		Expect(req.MaxOutputBytes).NotTo(BeZero())
	})

	It("keeps the reminder through export and restore", func() {
		status = " M main.go"
		script = []turnStep{say("Done."), say("Committed.")}
		_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "work"})
		Expect(err).NotTo(HaveOccurred())

		data, err := conv.ExportState()
		Expect(err).NotTo(HaveOccurred())
		state, err := decodeState(data)
		Expect(err).NotTo(HaveOccurred())

		var script2 []turnStep
		var sessions2 []*turnSession
		restored := newInteractiveConversation(&script2, &sessions2)
		restored.applyState(state)
		Expect(restored.transcript()).To(Equal(conv.transcript()))
		Expect(state.Requests).To(Equal([]string{"work"}))
	})

	It("ends the turn without a reminder when the workspace is clean", func() {
		script = []turnStep{say("Nothing to change.")}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "check it"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		Expect(res.Text).To(Equal("Nothing to change."))
		Expect(runner.calls).To(HaveLen(1))
		Expect(reminders()).To(BeEmpty())
	})

	It("does not remind after a question", func() {
		status = " M main.go"
		script = []turnStep{toolStep("ask-1", "ask_user", func(ctx context.Context) llms.MessagePart {
			out, err := (&askUserTool{state: conv.toolkit.ask}).Execute(ctx, &AskUserInput{Question: "Which one?"})
			Expect(err).NotTo(HaveOccurred())
			return llms.NewToolResultPart("ask-1", "ask_user", out.Message, "")
		})}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "rename it"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeInputRequested))
		Expect(runner.calls).To(BeEmpty())
		Expect(reminders()).To(BeEmpty())
	})

	It("does not remind after an interrupt", func() {
		status = " M main.go"
		waiting := make(chan struct{})
		script = []turnStep{func(ctx context.Context, _ *turnSession) (string, bool, error) {
			close(waiting)
			<-ctx.Done()
			return "", true, ctx.Err()
		}}
		go func() {
			<-waiting
			Expect(conv.Interrupt()).To(BeTrue())
		}()
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "run the tests"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeInterrupted))
		Expect(runner.calls).To(BeEmpty())
		Expect(reminders()).To(BeEmpty())
	})

	It("stops the turn as interrupted when the interrupt comes during the status check", func() {
		runner.status = func(ctx context.Context) (*v1.ExecResponse, error) {
			Expect(conv.Interrupt()).To(BeTrue())
			<-ctx.Done()
			return nil, ctx.Err()
		}
		script = []turnStep{say("Done.")}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeInterrupted))
		Expect(reminders()).To(BeEmpty())
	})

	It("does not remind a chat without ChatGit", func() {
		status = " M main.go"
		conv.agentCtx.ChatGit = nil
		script = []turnStep{say("Changed it.")}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Text).To(Equal("Changed it."))
		Expect(runner.calls).To(BeEmpty())
		Expect(reminders()).To(BeEmpty())
	})

	It("does not remind after a turn that used its step budget", func() {
		status = " M main.go"
		script = []turnStep{func(_ context.Context, s *turnSession) (string, bool, error) {
			s.resultErr = &llms.MaxStepsError{}
			return "half way", true, nil
		}}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "big job"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeStepLimit))
		Expect(runner.calls).To(BeEmpty())
	})

	It("ends the turn normally when the status check fails", func() {
		runner.status = func(context.Context) (*v1.ExecResponse, error) {
			return nil, errors.New("bridge closed")
		}
		script = []turnStep{say("Done.")}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		Expect(res.Text).To(Equal("Done."))
		Expect(reminders()).To(BeEmpty())

		runner.status = func(context.Context) (*v1.ExecResponse, error) {
			return &v1.ExecResponse{ExitCode: 128, Stderr: "fatal: not a git repository"}, nil
		}
		script = []turnStep{say("Again.")}
		res, err = conv.RunTurn(ctx, agent.UserMessage{Text: "more"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Outcome).To(Equal(agent.OutcomeReply))
		Expect(reminders()).To(BeEmpty())
	})

	It("lets a queued message go first and reminds when the turn would end after it", func() {
		status = " M main.go"
		script = []turnStep{
			func(_ context.Context, s *turnSession) (string, bool, error) {
				Expect(conv.Enqueue(agent.UserMessage{Text: "also the docs"})).To(BeTrue())
				return say("Done.")(ctx, s)
			},
			say("Docs too."),
			say("Committed."),
		}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Text).To(Equal("Committed."))
		Expect(runner.callCount()).To(Equal(1))
		Expect(sessions).To(HaveLen(3))
		Expect(textOf(sessions[1].injected[0])).To(Equal("also the docs"))
		Expect(reminders()).To(HaveLen(1))
	})

	It("reminds again in the next turn", func() {
		status = " M main.go"
		script = []turnStep{say("One."), say("Committed one.")}
		_, err := conv.RunTurn(ctx, agent.UserMessage{Text: "first"})
		Expect(err).NotTo(HaveOccurred())
		script = []turnStep{say("Two."), say("Committed two.")}
		_, err = conv.RunTurn(ctx, agent.UserMessage{Text: "second"})
		Expect(err).NotTo(HaveOccurred())
		Expect(reminders()).To(HaveLen(2))
	})
})
