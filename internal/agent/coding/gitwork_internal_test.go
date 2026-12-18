package coding

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// further than it means to. status gives the git status part of the answer;
// merging decides the merge marker line before it.
type statusRunner struct {
	sandbox.RunnerProxy
	mu      sync.Mutex
	status  func(ctx context.Context) (*v1.ExecResponse, error)
	merging bool
	calls   []*v1.ExecRequest
}

func (r *statusRunner) Exec(ctx context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	merging := r.merging
	r.mu.Unlock()
	resp, err := r.status(ctx)
	if err == nil && resp != nil && resp.ExitCode == 0 && !resp.TimedOut {
		marker := "kvarn-merge no\n"
		if merging {
			marker = "kvarn-merge yes\n"
		}
		resp.Stdout = marker + resp.Stdout
	}
	return resp, err
}

// expectStatusRequest checks that req is the workspace status command.
func expectStatusRequest(req *v1.ExecRequest) {
	GinkgoHelper()
	Expect(req.Command).To(Equal("sh"))
	Expect(req.Args).To(HaveLen(2))
	Expect(req.Args[0]).To(Equal("-c"))
	Expect(req.Args[1]).To(ContainSubstring("git rev-parse -q --verify MERGE_HEAD"))
	Expect(req.Args[1]).To(ContainSubstring("git --no-optional-locks status --porcelain=v1 --untracked-files=normal"))
}

func (r *statusRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

var _ = Describe("version control prompt of an agent that commits", func() {
	render := func(m *Mode, git *agent.GitWork) string {
		return m.systemPrompt("shop", "git@example.com:acme/shop.git", "kvarn/chat", nil, BuiltinSubAgents(), forgeconfig.Content{}, git)
	}
	withHead := &agent.GitWork{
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
		p := render(ModeInteractive, &agent.GitWork{BaseBranch: "main"})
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
		p := render(ModeInteractive, &agent.GitWork{BaseBranch: "main", RecentCommits: subjects})
		Expect(p).NotTo(ContainSubstring("\n## Injected section"))
		var sample []string
		for _, line := range strings.Split(p, "\n") {
			if strings.HasPrefix(line, "  - feat: Change ") {
				sample = append(sample, line)
			}
		}
		Expect(sample).To(HaveLen(gitStyleMaxSubjects))
		Expect(sample[0]).To(HavePrefix("  - feat: Change 0 "), "newest first, as given")
		for _, line := range sample {
			Expect(utf8.RuneCountInString(strings.TrimPrefix(line, "  - "))).To(BeNumerically("<=", gitStyleMaxSubjectRunes))
		}
	})

	It("keeps today's text for a chat without GitWork", func() {
		p := render(ModeInteractive, nil)
		Expect(p).To(Equal(ModeInteractive.SystemPrompt("shop", "git@example.com:acme/shop.git", "kvarn/chat", nil, BuiltinSubAgents(), forgeconfig.Content{})))
		Expect(p).To(ContainSubstring("Do not run git commands that write"))
		Expect(p).To(ContainSubstring("Do not try to commit, push or open a pull request yourself"))
	})

	It("does not change a read-only mode", func() {
		for _, m := range []*Mode{ModeReview, ModeResearch, ModeReview.AsInteractive(), ModeResearch.AsInteractive()} {
			Expect(render(m, withHead)).To(Equal(render(m, nil)), "mode %s", m.Name)
		}
	})

	It("merges with git when a chat runs resolve-conflicts", func() {
		p := render(ModeResolveConflicts.AsInteractive(), withHead)
		Expect(p).To(ContainSubstring("1. Run `git fetch origin`, then `git merge origin/develop`."))
		Expect(p).NotTo(ContainSubstring("merge_branch"))
		Expect(p).NotTo(ContainSubstring("finish_merge"))
	})
})

var _ = Describe("batch version control prompt", func() {
	render := func(m *Mode, git *agent.GitWork) string {
		return m.systemPrompt("shop", "git@example.com:acme/shop.git", "kvarn/run", nil, BuiltinSubAgents(), forgeconfig.Content{}, git)
	}
	newPR := &agent.GitWork{
		BaseBranch:    "develop",
		RecentCommits: []string{"feat(blog): Show publication dates"},
	}
	onPR := &agent.GitWork{
		BaseBranch:    "develop",
		HeadBranch:    "kvarn/blog-dates",
		RecentCommits: []string{"feat(blog): Show publication dates"},
	}
	writing := []*Mode{ModeAuto, ModeImplement, ModeFix, ModeFeedback, ModeResolveConflicts}

	It("keeps the prompt of every batch mode without GitWork", func() {
		for _, m := range append(writing, ModeReview, ModeResearch) {
			p := render(m, nil)
			Expect(p).To(Equal(m.SystemPrompt("shop", "git@example.com:acme/shop.git", "kvarn/run", nil, BuiltinSubAgents(), forgeconfig.Content{})), "mode %s", m.Name)
		}
		Expect(render(ModeAuto, nil)).To(ContainSubstring("Do not run git commands that write"))
	})

	It("tells every writing batch mode to commit, and that kvarn delivers when the run ends", func() {
		for _, m := range writing {
			for _, git := range []*agent.GitWork{newPR, onPR} {
				p := render(m, git)
				Expect(strings.Count(p, "## Version control")).To(Equal(1), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("You commit your own work with git in this workspace. When the run ends, kvarn checks your commits and delivers them as they are."), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("Commit as you work"), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("  - feat(blog): Show publication dates\n"), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("`git merge origin/develop`"), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("kvarn pushes your commits when the run ends."), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("If changes are not committed when the run ends, kvarn commits them"), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("commit the fixes"), "mode %s", m.Name)
				Expect(p).To(ContainSubstring("Sub-agents do not commit"), "mode %s", m.Name)

				Expect(p).NotTo(ContainSubstring("Do not run git commands that write"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("kvarn commits and pushes for you"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("merge_branch"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("finish_merge"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("the user"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("submit"), "mode %s", m.Name)
				section := p[strings.Index(p, "## Version control"):]
				section = section[:strings.Index(section[1:], "\n## ")+1]
				Expect(section).NotTo(ContainSubstring("turn"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("will be used for the commit message"), "mode %s", m.Name)
			}
		}
	})

	It("names the pull request's branch when the run has one", func() {
		p := render(ModeFeedback, onPR)
		Expect(p).To(ContainSubstring("Never amend, rebase, reset or otherwise rewrite commits that are already on origin/kvarn/blog-dates"))
		Expect(p).NotTo(ContainSubstring("There is no pull request yet"))

		p = render(ModeImplement, newPR)
		Expect(p).To(ContainSubstring("There is no pull request yet. kvarn opens one when the run ends, so there is no head branch on origin yet."))
		Expect(p).NotTo(ContainSubstring("Never amend"))
	})

	It("says what the summary becomes", func() {
		for _, m := range []*Mode{ModeAuto, ModeImplement, ModeFix} {
			Expect(render(m, newPR)).To(ContainSubstring("This summary will be used for the pull request description"), "mode %s", m.Name)
		}
		p := render(ModeFeedback, onPR)
		Expect(p).To(ContainSubstring("Your commits land on the same branch, after the commits that are already on it."))
		Expect(p).To(ContainSubstring("This summary becomes the comment posted back on the pull request."))
		Expect(p).NotTo(ContainSubstring("follow-up commit"))
	})

	It("has resolve-conflicts merge origin/<base> with git and commit the merge", func() {
		p := render(ModeResolveConflicts, onPR)
		Expect(p).To(ContainSubstring("has fallen behind its base branch, develop."))
		Expect(p).To(ContainSubstring("1. Run `git fetch origin`, then `git merge origin/develop`."))
		Expect(p).To(ContainSubstring("4. Run the project's build and tests."))
		Expect(p).To(ContainSubstring("5. Stage the files by name and commit the merge with `git commit --no-edit`"))
		Expect(p).To(ContainSubstring("nothing else"))
	})

	It("says that resolve-conflicts cannot merge in a run without GitWork", func() {
		p := render(ModeResolveConflicts, nil)
		Expect(p).To(ContainSubstring("This run cannot do that: it cannot commit, and a merge is a commit."))
		Expect(p).To(ContainSubstring("Say that this run cannot merge"))
		Expect(p).NotTo(ContainSubstring("git merge origin/"))
	})

	It("names no merge tools in any prompt or sub-agent", func() {
		for _, m := range append(writing, ModeReview, ModeResearch) {
			for _, git := range []*agent.GitWork{nil, newPR, onPR} {
				p := render(m, git)
				Expect(p).NotTo(ContainSubstring("merge tool"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("merge_branch"), "mode %s", m.Name)
				Expect(p).NotTo(ContainSubstring("finish_merge"), "mode %s", m.Name)
			}
		}
		for _, sub := range BuiltinSubAgents() {
			Expect(sub.Description).NotTo(ContainSubstring("merge tools"), sub.Name)
		}
	})

	It("adapts a custom mode that extends a writing mode", func() {
		reg, err := Merge(map[string]Spec{"house": {Extends: "resolve-conflicts", Prompt: "House rules."}})
		Expect(err).NotTo(HaveOccurred())
		m, err := reg.Lookup("house")
		Expect(err).NotTo(HaveOccurred())
		p := render(m, onPR)
		Expect(p).To(ContainSubstring("`git merge origin/develop`"))
		Expect(p).To(ContainSubstring("House rules."))
		Expect(p).NotTo(ContainSubstring("merge_branch"))
		Expect(p).NotTo(ContainSubstring("Do not run git commands that write"))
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

	It("is set on the parent toolkit of a writing run with GitWork only", func() {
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
		git := &agent.GitWork{BaseBranch: "main"}

		chat, err := a.open(ctx, &agent.Context{Mode: ModeInteractive, GitWork: git}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(chat.toolkit.parentCommits).To(BeTrue())

		plain, err := a.open(ctx, &agent.Context{Mode: ModeInteractive}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(plain.toolkit.parentCommits).To(BeFalse())

		batch, err := a.open(ctx, &agent.Context{Mode: ModeImplement, GitWork: git}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(batch.toolkit.parentCommits).To(BeTrue())

		plainBatch, err := a.open(ctx, &agent.Context{Mode: ModeImplement}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(plainBatch.toolkit.parentCommits).To(BeFalse())

		review, err := a.open(ctx, &agent.Context{Mode: ModeReview, GitWork: git}, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(review.toolkit.parentCommits).To(BeFalse())

		batchReview, err := a.open(ctx, &agent.Context{Mode: ModeReview, GitWork: git}, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(batchReview.toolkit.parentCommits).To(BeFalse())
	})
})

var _ = Describe("CommitReminder", func() {
	It("is marked as a message from kvarn and shows the status", func() {
		r := CommitReminder(" M main.go\n?? notes.txt", false)
		Expect(r).To(HavePrefix("[Automatic message from kvarn, not from the user."))
		Expect(r).To(HaveSuffix("]"))
		Expect(r).To(ContainSubstring("\n\n M main.go\n?? notes.txt\n\n"))
		Expect(r).NotTo(ContainSubstring("merge"))
	})

	It("asks to commit a merge that is in progress", func() {
		r := CommitReminder("M  main.go", true)
		Expect(r).To(ContainSubstring("a merge is in progress that is not committed"))
		Expect(r).To(ContainSubstring("\n\nM  main.go\n\n"))
		Expect(r).To(ContainSubstring("`git commit --no-edit`"))
		Expect(r).To(ContainSubstring("`git merge --abort`"))

		empty := RunCommitReminder("", true)
		Expect(empty).To(ContainSubstring("a merge is in progress that is not committed. Finish the merge now"))
		Expect(empty).NotTo(ContainSubstring("\n\n"))
	})

	It("has a form for a batch run that names no user and no turn", func() {
		r := RunCommitReminder(" M main.go", false)
		Expect(r).To(HavePrefix("[Automatic message from kvarn, not part of the task. The run is about to end"))
		Expect(r).To(HaveSuffix("]"))
		Expect(r).To(ContainSubstring("\n\n M main.go\n\n"))
		Expect(r).NotTo(ContainSubstring("user"))
		Expect(r).NotTo(ContainSubstring("turn"))
	})

	It("caps a long status", func() {
		var lines []string
		for i := range 500 {
			lines = append(lines, fmt.Sprintf("?? generated/file-%03d.txt", i))
		}
		r := CommitReminder(strings.Join(lines, "\n"), false)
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
		conv.agentCtx.GitWork = &agent.GitWork{BaseBranch: "main"}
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
		Expect(textOf(sessions[1].injected[0])).To(Equal(CommitReminder(" M main.go\n?? notes.txt", false)))
		Expect(reminders()).To(HaveLen(1))
		Expect(conv.checkTask()).To(Equal("fix the bug"), "the reminder is not a request from the user")

		Expect(runner.calls).To(HaveLen(1), "one reminder per turn: the second end does not look again")
		req := runner.calls[0]
		expectStatusRequest(req)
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

	It("reminds to commit a merge that git status does not show", func() {
		runner.merging = true
		script = []turnStep{say("Merged main."), say("Committed the merge.")}
		res, err := conv.RunTurn(ctx, agent.UserMessage{Text: "merge main"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Text).To(Equal("Committed the merge."))
		Expect(sessions).To(HaveLen(2))
		Expect(textOf(sessions[1].injected[0])).To(Equal(CommitReminder("", true)))
		Expect(reminders()).To(HaveLen(1))
		Expect(runner.calls).To(HaveLen(1), "one reminder per turn")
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

	It("does not remind a chat without GitWork", func() {
		status = " M main.go"
		conv.agentCtx.GitWork = nil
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

// newBatchConversation builds a batch conversation in mode on scripted
// sessions, the way Start would on real ones.
func newBatchConversation(mode *Mode, script *[]turnStep, sessions *[]*turnSession) *codingConversation {
	c := &codingConversation{
		agentCtx:  &agent.Context{Prompt: "the task", Mode: mode},
		mode:      mode,
		textBufs:  make(map[string]*strings.Builder),
		turns:     make(map[string]*turnState),
		subModels: make(map[string]string),
		toolkit:   &CodingToolkit{tasks: NewTaskList()},
	}
	c.start = func(_ context.Context, msgs ...*llms.Message) (agentSession, error) {
		s := &turnSession{seed: slices.Clone(msgs), msgs: slices.Clone(msgs), script: script}
		*sessions = append(*sessions, s)
		return s, nil
	}
	sess, err := c.start(context.Background(), firstMessage(c.agentCtx.Prompt, nil))
	Expect(err).NotTo(HaveOccurred())
	c.sess = sess
	return c
}

// localRunner runs a command on the host, in the request's working
// directory.
type localRunner struct {
	sandbox.RunnerProxy
}

func (localRunner) Exec(ctx context.Context, req *v1.ExecRequest) (*v1.ExecResponse, error) {
	cmd := exec.CommandContext(ctx, req.Command, req.Args...)
	cmd.Dir = req.WorkingDir
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &v1.ExecResponse{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: int32(exitErr.ExitCode())}, nil
	}
	if err != nil {
		return nil, err
	}
	return &v1.ExecResponse{Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

var _ = Describe("workspace status in a real repository", func() {
	var (
		conv *codingConversation
		dir  string
		ctx  context.Context
	)

	run := func(args ...string) {
		GinkgoHelper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
	}
	write := func(name, content string) {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		run("init", "-q", "-b", "main")
		run("config", "user.email", "test@example.com")
		run("config", "user.name", "Test")
		run("config", "commit.gpgsign", "false")
		write("main.go", "package main\n")
		run("add", "main.go")
		run("commit", "-q", "-m", "first")
		run("checkout", "-q", "-b", "feature")
		write("feature.go", "package main\n")
		run("add", "feature.go")
		run("commit", "-q", "-m", "feature")
		run("checkout", "-q", "main")
		conv = &codingConversation{toolkit: &CodingToolkit{runner: localRunner{}, workingDir: dir}}
	})

	It("reports a clean workspace", func() {
		status, merging, err := conv.workspaceStatus(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(BeEmpty())
		Expect(merging).To(BeFalse())
	})

	It("reports a merge whose changes are all staged", func() {
		run("merge", "--no-commit", "--no-ff", "feature")
		status, merging, err := conv.workspaceStatus(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal("A  feature.go"))
		Expect(merging).To(BeTrue())
	})

	It("reports a merge that changes no file", func() {
		run("merge", "--no-commit", "-s", "ours", "feature")
		status, merging, err := conv.workspaceStatus(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(BeEmpty(), "git status shows nothing for this merge")
		Expect(merging).To(BeTrue())
	})
})

var _ = Describe("commit reminder at the end of a batch run", func() {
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
		conv = newBatchConversation(ModeImplement, &script, &sessions)
		conv.agentCtx.GitWork = &agent.GitWork{BaseBranch: "main"}
		runner = &statusRunner{status: func(context.Context) (*v1.ExecResponse, error) {
			return &v1.ExecResponse{Stdout: status}, nil
		}}
		conv.toolkit.runner = runner
		conv.toolkit.workingDir = "/home/kvarn/workspace"
	})

	reminders := func() []string {
		var out []string
		for _, m := range conv.sess.Messages() {
			if m.Role == llms.RoleUser && strings.HasPrefix(textOf(m), "[Automatic message from kvarn") {
				out = append(out, textOf(m))
			}
		}
		return out
	}

	It("reminds once when the workspace has changes, and the run goes on", func() {
		status = " M main.go\n?? notes.txt\n"
		script = []turnStep{say("I changed main.go."), say("Committed the change.")}
		text, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal("Committed the change."))
		Expect(sessions).To(HaveLen(2), "a finished session makes no more calls, so the reminder goes to a new one")
		Expect(sessions[1].injected).To(HaveLen(1))
		Expect(textOf(sessions[1].injected[0])).To(Equal(RunCommitReminder(" M main.go\n?? notes.txt", false)))
		Expect(runner.callCount()).To(Equal(1), "one reminder per pass: the second end does not look again")
		expectStatusRequest(runner.calls[0])
	})

	It("reminds to commit a resolved merge, once in the run", func() {
		runner.merging = true
		status = "M  main.go\n"
		script = []turnStep{say("Merged main."), say("Committed the merge.")}
		text, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal("Committed the merge."))
		Expect(textOf(sessions[1].injected[0])).To(Equal(RunCommitReminder("M  main.go", true)))
		Expect(reminders()).To(HaveLen(1))
		Expect(runner.callCount()).To(Equal(1))
	})

	It("ends without a reminder when the workspace is clean", func() {
		script = []turnStep{say("Done.")}
		text, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal("Done."))
		Expect(sessions).To(HaveLen(1))
		Expect(runner.callCount()).To(Equal(1))
		Expect(reminders()).To(BeEmpty())
	})

	It("reminds again in a validation fix pass", func() {
		status = " M main.go"
		script = []turnStep{say("Done."), say("Committed."), say("Fixed the build."), say("Committed the fix.")}
		_, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		text, err := conv.Run(ctx, "validation failed: build broke")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal("Committed the fix."))
		Expect(reminders()).To(HaveLen(2))
	})

	It("does not remind after a pass that used its step budget", func() {
		status = " M main.go"
		script = []turnStep{func(_ context.Context, s *turnSession) (string, bool, error) {
			s.resultErr = &llms.MaxStepsError{}
			return "half way", true, nil
		}}
		_, err := conv.Run(ctx, "")
		Expect(err).To(HaveOccurred())
		Expect(runner.calls).To(BeEmpty())
	})

	It("ends normally when the status check fails", func() {
		runner.status = func(context.Context) (*v1.ExecResponse, error) {
			return nil, errors.New("bridge closed")
		}
		script = []turnStep{say("Done.")}
		text, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(Equal("Done."))
		Expect(reminders()).To(BeEmpty())
	})

	It("does not remind a run without GitWork or in a read-only mode", func() {
		status = " M main.go"
		conv.agentCtx.GitWork = nil
		script = []turnStep{say("Changed it.")}
		_, err := conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.calls).To(BeEmpty())

		script, sessions = nil, nil
		conv = newBatchConversation(ModeReview, &script, &sessions)
		conv.agentCtx.GitWork = &agent.GitWork{BaseBranch: "main"}
		conv.toolkit.runner = runner
		script = []turnStep{say("Reviewed.")}
		_, err = conv.Run(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(runner.calls).To(BeEmpty())
	})
})
