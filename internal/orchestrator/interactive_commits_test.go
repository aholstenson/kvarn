package orchestrator_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

// The commit author a chat's agent commits as: the default of the forge
// config, which the test forge does not change.
const (
	agentName  = "kvarn"
	agentEmail = "kvarn@noreply"
)

// commitAs commits one file in dir as name and email and returns the
// commit.
func commitAs(dir, file, content, subject, name, email string) string {
	GinkgoHelper()
	Expect(os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644)).To(Succeed())
	gitIn(dir, "add", "--", file)
	gitIn(dir, "-c", "user.name="+name, "-c", "user.email="+email, "-c", "commit.gpgsign=false",
		"commit", "-q", "-m", subject)
	return gitIn(dir, "rev-parse", "HEAD")
}

// agentCommit commits one file in the guest workspace dir the way the agent
// does.
func agentCommit(dir, file, content, subject string) string {
	GinkgoHelper()
	return commitAs(dir, file, content, subject, agentName, agentEmail)
}

// fromKvarn reports whether msg is a message that kvarn sent to the agent,
// and not one from the user.
func fromKvarn(msg agent.UserMessage) bool {
	return strings.HasPrefix(msg.Text, "[Automatic message from kvarn")
}

// userText is the text of msg that the user wrote: kvarn can put a notice in
// front of it, also in front of a message of its own. It is empty for a
// message that only kvarn wrote.
func userText(msg agent.UserMessage) string {
	text := msg.Text
	for fromKvarn(agent.UserMessage{Text: text}) {
		i := strings.Index(text, "]\n\n")
		if i < 0 {
			return ""
		}
		text = text[i+3:]
	}
	return text
}

// gitOK reports whether git succeeds in dir.
func gitOK(dir string, args ...string) bool {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd.Run() == nil
}

var _ = Describe("Chats that commit with git", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	// onTurn sets what each turn of the agent does. Messages from kvarn do
	// nothing unless kvarnTurn is set.
	onTurn := func(user func(dir string, msg agent.UserMessage), kvarnTurn func(dir string, msg agent.UserMessage)) {
		h.env.chat.mu.Lock()
		defer h.env.chat.mu.Unlock()
		h.env.chat.onTurn = func(dir string, msg agent.UserMessage) {
			defer GinkgoRecover()
			if text := userText(msg); text != "" {
				if user != nil {
					user(dir, agent.UserMessage{Text: text})
				}
			} else if kvarnTurn != nil {
				kvarnTurn(dir, msg)
			}
		}
	}
	suspendInfo := func(id string) *session.SuspendInfo {
		GinkgoHelper()
		info, err := h.env.sessionMgr.GetSuspendInfo(h.ctx, id)
		Expect(err).NotTo(HaveOccurred())
		return info
	}
	workspace := func(i int) string {
		GinkgoHelper()
		sbs := h.env.allSandboxes()
		Expect(len(sbs)).To(BeNumerically(">", i))
		return sbs[i].workingDir
	}
	// kvarnMessages are the messages that only kvarn wrote to the agent.
	kvarnMessages := func() []string {
		var out []string
		for _, m := range h.env.chat.received() {
			if userText(m) == "" {
				out = append(out, m.Text)
			}
		}
		return out
	}
	// pushedBranches counts the branches that deliveries pushed to the forge.
	pushedBranches := func() int {
		return len(strings.Fields(gitIn(h.env.bareDir, "for-each-ref", "--format=%(refname)", "refs/heads/kvarn")))
	}
	base := func() string { return gitIn(h.env.bareDir, "rev-parse", "main") }

	Describe("at the end of a turn", func() {
		It("takes the guest's commits and its uncommitted changes to the host", func() {
			onTurn(func(dir string, msg agent.UserMessage) {
				switch msg.Text {
				case "commit the rest":
					gitIn(dir, "add", "b.txt")
					gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
						"commit", "-q", "-m", "Add b")
				case "do nothing":
				default:
					agentCommit(dir, "a.txt", "a\n", "Add a")
					Expect(os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
				}
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			ws := workspace(0)
			head := gitIn(ws, "rev-parse", "HEAD")

			info := suspendInfo(id)
			clone := info.ClonePath
			Expect(info.HeadCommit).To(Equal(head))
			Expect(gitIn(clone, "rev-parse", "refs/kvarn/head")).To(Equal(head))
			wip := gitIn(clone, "rev-parse", "refs/kvarn/wip")
			Expect(info.CheckpointCommit).To(Equal(wip))
			Expect(gitIn(clone, "rev-parse", wip+"^")).To(Equal(head))
			Expect(gitIn(clone, "ls-tree", "--name-only", wip)).To(ContainSubstring("b.txt"))
			Expect(gitIn(clone, "log", "--format=%s", "-n", "1", head)).To(Equal("Add a"))
			Expect(gitIn(ws, "status", "--porcelain")).To(Equal("?? b.txt"), "the sync changes nothing in the guest")
			// The commits of the stored conversation have refs of their own.
			Expect(gitIn(clone, "rev-parse", "refs/kvarn/stored/head")).To(Equal(head))
			Expect(gitIn(clone, "rev-parse", "refs/kvarn/stored/wip")).To(Equal(wip))

			h.turn(svc, id, "commit the rest")
			head = gitIn(ws, "rev-parse", "HEAD")
			info = suspendInfo(id)
			Expect(info.HeadCommit).To(Equal(head))
			Expect(info.CheckpointCommit).To(Equal(head), "a clean workspace has no WIP commit")
			Expect(gitOK(clone, "rev-parse", "--verify", "--quiet", "refs/kvarn/wip")).To(BeFalse())
			Expect(gitIn(clone, "for-each-ref", "refs/kvarn/import/")).To(BeEmpty())
			Expect(gitIn(clone, "rev-parse", "refs/kvarn/stored/head")).To(Equal(head))
			Expect(gitOK(clone, "rev-parse", "--verify", "--quiet", "refs/kvarn/stored/wip")).To(BeFalse())

			// Nothing new in the guest: only the refs are written again.
			h.turn(svc, id, "do nothing")
			info = suspendInfo(id)
			Expect(info.HeadCommit).To(Equal(head))
			Expect(info.CheckpointCommit).To(Equal(head))
		})

		It("starts a cold resume at the head with the uncommitted changes back", func() {
			h.env.provider.unsupported = true
			onTurn(func(dir string, _ agent.UserMessage) {
				agentCommit(dir, "a.txt", "a\n", "Add a")
				Expect(os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
				Expect(os.Remove(filepath.Join(dir, "hello.txt"))).To(Succeed())
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			head := gitIn(workspace(0), "rev-parse", "HEAD")

			_, err := svc.SuspendSession(h.ctx, &v1.SuspendSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			h.settlesAs(id, session.StateSuspended)
			_, err = svc.ResumeSession(h.ctx, &v1.ResumeSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			h.settlesAs(id, session.StateAwaitingInput)

			ws := workspace(1)
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(head))
			Expect(gitIn(ws, "diff", "--cached", "--name-only")).To(BeEmpty(), "the index is the head")
			Expect(gitIn(ws, "diff", "--name-status")).To(Equal("D\thello.txt"))
			Expect(gitIn(ws, "ls-files", "--others", "--exclude-standard")).To(Equal("b.txt"))
		})

		It("restores a conversation and a record stored without a head", func() {
			h.env.provider.unsupported = true
			onTurn(func(dir string, _ agent.UserMessage) {
				Expect(os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
			}, nil)
			first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(first)
			stop(first)

			// The stored forms of a chat whose guest made no commits: the
			// conversation has format 2, and the record names no head.
			blob, err := h.env.sessionMgr.GetTranscript(h.ctx, id)
			Expect(err).NotTo(HaveOccurred())
			zr, err := gzip.NewReader(bytes.NewReader(blob))
			Expect(err).NotTo(HaveOccurred())
			data, err := io.ReadAll(zr)
			Expect(err).NotTo(HaveOccurred())
			var stored map[string]any
			Expect(json.Unmarshal(data, &stored)).To(Succeed())
			Expect(stored).To(HaveKey("head"))
			delete(stored, "head")
			stored["format"] = 2
			data, err = json.Marshal(stored)
			Expect(err).NotTo(HaveOccurred())
			var buf bytes.Buffer
			zw := gzip.NewWriter(&buf)
			_, err = zw.Write(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(zw.Close()).To(Succeed())
			Expect(h.env.sessionMgr.PutTranscript(h.ctx, id, buf.Bytes())).To(Succeed())
			info := suspendInfo(id)
			info.HeadCommit = ""
			Expect(h.env.sessionMgr.SaveSuspendInfo(h.ctx, info)).To(Succeed())
			gitIn(info.ClonePath, "update-ref", "-d", "refs/kvarn/head")

			second := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			_, err = second.ResumeSession(h.ctx, &v1.ResumeSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			h.settlesAs(id, session.StateAwaitingInput)

			ws := workspace(1)
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(base()), "the head is the base commit")
			Expect(gitIn(ws, "status", "--porcelain")).To(Equal("?? b.txt"))
		})
	})

	Describe("a submit", func() {
		It("delivers the agent's commits as they are", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				agentCommit(dir, "a.txt", "a\n", "Add a")
				agentCommit(dir, "b.txt", "b\n", "Add b")
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			ws := workspace(0)
			head := gitIn(ws, "rev-parse", "HEAD")

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			Expect(res.Commit).To(Equal(head))
			Expect(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+res.Branch)).To(Equal(head))
			Expect(gitIn(h.env.bareDir, "log", "--format=%s", "main.."+res.Branch)).To(Equal("Add b\nAdd a"))
			Expect(kvarnMessages()).To(BeEmpty(), "a clean workspace gets no reminder")
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(head))
		})

		It("reports nothing new when the agent's commits cancel out", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				agentCommit(dir, "a.txt", "a\n", "Add a")
				gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
					"revert", "--no-edit", "HEAD")
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			Expect(gitIn(workspace(0), "rev-list", "--count", "HEAD", "^"+base())).To(Equal("2"))

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitNothingNew), res.Message)
			Expect(res.Message).To(Equal("Nothing new to submit"))
			Expect(pushedBranches()).To(BeZero())
			h.settlesAs(id, session.StateAwaitingInput)
		})

		It("commits the changes the agent left on top of its commits", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				agentCommit(dir, "a.txt", "a\n", "Add a")
				Expect(os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			ws := workspace(0)
			head := gitIn(ws, "rev-parse", "HEAD")

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			msgs := kvarnMessages()
			Expect(msgs).To(HaveLen(1))
			Expect(msgs[0]).To(ContainSubstring("not committed"))
			Expect(msgs[0]).To(ContainSubstring("b.txt"))

			tip := gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+res.Branch)
			Expect(res.Commit).To(Equal(tip))
			Expect(gitIn(h.env.bareDir, "rev-parse", tip+"^")).To(Equal(head))
			Expect(gitIn(h.env.bareDir, "log", "-n", "1", "--format=%s", tip)).To(Equal("Apply remaining agent changes"))
			Expect(gitIn(h.env.bareDir, "log", "-n", "1", "--format=%an <%ae>", tip)).To(Equal(agentName + " <" + agentEmail + ">"))
			Expect(gitIn(h.env.bareDir, "ls-tree", "--name-only", tip)).To(ContainSubstring("b.txt"))

			// The guest has the host's commit in its history, and nothing is
			// left to commit.
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(tip))
			Expect(gitIn(ws, "status", "--porcelain")).To(BeEmpty())
			Expect(suspendInfo(id).HeadCommit).To(Equal(tip))
		})

		It("pushes the checked tree, whatever the guest's attributes ask for", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				// A file with CRLF line ends, committed while no attribute
				// asked for a conversion, then attributes that ask for a
				// conversion and a filter, left uncommitted. The file is
				// older than the index, so the guest's own git never reads
				// it again and its blob keeps the CRLF line ends.
				path := filepath.Join(dir, "crlf.txt")
				Expect(os.WriteFile(path, []byte("one\r\ntwo\r\n"), 0o644)).To(Succeed())
				old := time.Now().Add(-time.Hour)
				Expect(os.Chtimes(path, old, old)).To(Succeed())
				gitIn(dir, "add", "--", "crlf.txt")
				gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
					"commit", "-q", "-m", "Add crlf")
				Expect(os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("* text eol=crlf filter=kvarn-test\n"), 0o644)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "lf.txt"), []byte("lf\n"), 0o644)).To(Succeed())
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			checkpoint := suspendInfo(id).CheckpointCommit

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			clone := suspendInfo(id).ClonePath
			Expect(gitIn(h.env.bareDir, "rev-parse", res.Commit+"^{tree}")).To(Equal(gitIn(clone, "rev-parse", checkpoint+"^{tree}")))
			out, err := exec.Command("git", "-C", h.env.bareDir, "cat-file", "blob", res.Commit+":crlf.txt").Output()
			Expect(err).NotTo(HaveOccurred())
			Expect(string(out)).To(Equal("one\r\ntwo\r\n"))
		})

		It("squashes the work of an agent that made no commits, as before", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				Expect(os.WriteFile(filepath.Join(dir, "work.txt"), []byte("work\n"), 0o644)).To(Succeed())
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			ws := workspace(0)

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			Expect(kvarnMessages()).To(HaveLen(1), "the agent got one reminder to commit")
			Expect(gitIn(h.env.bareDir, "log", "--format=%s", "main.."+res.Branch)).To(Equal("Add the chat changes"))
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(res.Commit))
			Expect(gitIn(ws, "status", "--porcelain")).To(BeEmpty())

			// The next submit builds on the squash commit.
			h.env.forgeInst.mu.Lock()
			h.env.forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
				Ref: "1", State: "open", HeadBranch: res.Branch, HeadSHA: res.Commit, BaseBranch: "main",
				URL: "https://github.com/test/repo/pull/1",
			}
			h.env.forgeInst.mu.Unlock()
			onTurn(func(dir string, _ agent.UserMessage) {
				agentCommit(dir, "more.txt", "more\n", "Add more")
			}, nil)
			h.turn(svc, id, "add more")
			again := h.finalResult(id, h.submitFor(svc, id))
			Expect(again.Outcome).To(Equal(session.SubmitDelivered))
			Expect(gitIn(h.env.bareDir, "rev-parse", again.Commit+"^")).To(Equal(res.Commit))
		})

		It("refuses a history that lost a delivered commit after one fix turn", func() {
			onTurn(func(dir string, msg agent.UserMessage) {
				if msg.Text == "start over" {
					gitIn(dir, "reset", "-q", "--hard", base())
					agentCommit(dir, "c.txt", "c\n", "Add c")
					return
				}
				agentCommit(dir, "a.txt", "a\n", "Add a")
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			first := h.finalResult(id, h.submitFor(svc, id))
			Expect(first.Outcome).To(Equal(session.SubmitDelivered))
			h.settlesAs(id, session.StateAwaitingInput)

			h.turn(svc, id, "start over")
			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitStopped))
			Expect(res.Message).To(HavePrefix("Submit refused"))
			Expect(res.Message).To(ContainSubstring(first.Commit[:12]))
			msgs := kvarnMessages()
			Expect(msgs).To(HaveLen(1))
			Expect(msgs[0]).To(ContainSubstring("is no longer in the history of HEAD"))
			Expect(msgs[0]).To(ContainSubstring(first.Commit))
			Expect(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+first.Branch)).To(Equal(first.Commit))
		})

		It("gives the guest a delivered commit again when its adoption failed", func() {
			onTurn(func(dir string, msg agent.UserMessage) {
				if msg.Text == "add c" {
					agentCommit(dir, "c.txt", "c\n", "Add c")
					return
				}
				agentCommit(dir, "a.txt", "a\n", "Add a")
				Expect(os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)).To(Succeed())
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			ws := workspace(0)
			sb := h.env.allSandboxes()[0]
			head := gitIn(ws, "rev-parse", "HEAD")

			sb.failImport.Store(true)
			first := h.finalResult(id, h.submitFor(svc, id))
			Expect(first.Outcome).To(Equal(session.SubmitDelivered))
			h.settlesAs(id, session.StateAwaitingInput)
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(head), "the guest did not get the host's commit")
			sb.failImport.Store(false)

			second := h.finalResult(id, h.submitFor(svc, id))
			Expect(second.Outcome).To(Equal(session.SubmitNothingNew))
			for _, m := range kvarnMessages() {
				Expect(m).NotTo(ContainSubstring("is no longer in the history of HEAD"))
			}
			Expect(gitIn(ws, "rev-parse", "HEAD")).To(Equal(first.Commit))
			Expect(gitIn(ws, "status", "--porcelain")).To(BeEmpty())
			h.settlesAs(id, session.StateAwaitingInput)

			h.env.forgeInst.mu.Lock()
			h.env.forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
				Ref: "1", State: "open", HeadBranch: first.Branch, HeadSHA: first.Commit, BaseBranch: "main",
				URL: "https://github.com/test/repo/pull/1",
			}
			h.env.forgeInst.mu.Unlock()
			h.turn(svc, id, "add c")
			third := h.finalResult(id, h.submitFor(svc, id))
			Expect(third.Outcome).To(Equal(session.SubmitDelivered))
			Expect(gitIn(h.env.bareDir, "rev-parse", third.Commit+"^")).To(Equal(first.Commit))
		})

		It("refuses a commit by another author after one fix turn", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				commitAs(dir, "a.txt", "a\n", "Add a", "Someone", "someone@example.com")
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitStopped))
			Expect(res.Message).To(HavePrefix("Submit refused: kvarn does not accept these commits"))
			Expect(res.Message).To(ContainSubstring("Add a"))
			msgs := kvarnMessages()
			Expect(msgs).To(HaveLen(1))
			Expect(msgs[0]).To(ContainSubstring("the author is"))
			Expect(h.prCalls()).To(BeZero())
			Expect(pushedBranches()).To(BeZero())
		})

		It("delivers once the fix turn corrects the commits", func() {
			onTurn(func(dir string, _ agent.UserMessage) {
				commitAs(dir, "a.txt", "a\n", "Add a", "Someone", "someone@example.com")
			}, func(dir string, msg agent.UserMessage) {
				if strings.Contains(msg.Text, "refuses these commits") {
					gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
						"commit", "-q", "--amend", "--no-edit", "--reset-author")
				}
			})
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			Expect(gitIn(h.env.bareDir, "log", "-n", "1", "--format=%an", res.Commit)).To(Equal(agentName))
		})
		It("validates again after a fix turn that changes the work", func() {
			h.env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Check\n      run: \"true\"\n")
			onTurn(func(dir string, _ agent.UserMessage) {
				commitAs(dir, "a.txt", "a\n", "Add a", "Someone", "someone@example.com")
			}, func(dir string, msg agent.UserMessage) {
				if strings.Contains(msg.Text, "refuses these commits") {
					Expect(os.WriteFile(filepath.Join(dir, "fix.txt"), []byte("fix\n"), 0o644)).To(Succeed())
					gitIn(dir, "add", "fix.txt")
					gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
						"commit", "-q", "--amend", "--no-edit", "--reset-author")
				}
			})
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			runs := 0
			for _, e := range h.events(id) {
				if step, ok := e.(session.StepResultEvent); ok && step.Name == "Check" {
					runs++
				}
			}
			Expect(runs).To(Equal(2), "the fix turn's work is validated before it is delivered")
			Expect(gitIn(h.env.bareDir, "ls-tree", "--name-only", res.Commit)).To(ContainSubstring("fix.txt"))
			info := suspendInfo(id)
			Expect(gitIn(info.ClonePath, "rev-parse", res.Commit+"^{tree}")).To(Equal(gitIn(info.ClonePath, "rev-parse", info.CheckpointCommit+"^{tree}")))
		})
	})

	Describe("a submit with a merge that is not committed", func() {
		var url, upstream, work string

		BeforeEach(func() {
			DeferCleanup(orchestrator.SetGitRefreshIntervalForTest(0))
		})

		// mergeFix is how the fix message for the unfinished merge starts.
		const mergeFix = "The submit is stopped: in your workspace a merge of origin/main ("

		// startMerge starts a chat whose first turn commits a.txt. A person
		// then changes main, and the turn "merge" merges it from the chat's
		// git endpoint without a commit. kvarnTurn handles kvarn's messages.
		startMerge := func(kvarnTurn func(dir string, msg agent.UserMessage)) (*orchestrator.Service, string) {
			GinkgoHelper()
			onTurn(func(dir string, msg agent.UserMessage) {
				if msg.Text != "merge" {
					work = agentCommit(dir, "a.txt", "a\n", "Add a")
					return
				}
				gitIn(dir, "fetch", "-q", url, "+refs/heads/main:refs/remotes/origin/main")
				gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
					"merge", "-q", "--no-commit", "--no-ff", "refs/remotes/origin/main")
			}, kvarnTurn)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			h.env.mu.Lock()
			handler := h.env.bootGit[0]
			h.env.mu.Unlock()
			Expect(handler).NotTo(BeNil())
			srv := httptest.NewServer(handler)
			DeferCleanup(srv.Close)
			url = srv.URL + "/repo.git"

			h.env.commitFile("upstream.txt", "upstream\n")
			upstream = base()
			h.turn(svc, id, "merge")
			Expect(gitOK(workspace(0), "rev-parse", "-q", "--verify", "MERGE_HEAD")).To(BeTrue())
			return svc, id
		}

		It("gives the agent one fix turn and then delivers the merge commit", func() {
			svc, id := startMerge(func(dir string, msg agent.UserMessage) {
				if strings.Contains(msg.Text, mergeFix) {
					gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
						"commit", "-q", "--no-edit")
				}
			})

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered), res.Message)
			msgs := kvarnMessages()
			Expect(msgs).To(HaveLen(2))
			Expect(msgs[0]).To(ContainSubstring("a merge is in progress that is not committed"), "the reminder before the submit")
			Expect(msgs[1]).To(ContainSubstring(mergeFix))
			Expect(msgs[1]).To(ContainSubstring("`git commit --no-edit`"))
			Expect(msgs[1]).To(ContainSubstring("`git merge --abort`"))

			Expect(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+res.Branch)).To(Equal(res.Commit))
			Expect(gitIn(h.env.bareDir, "rev-parse", res.Commit+"^1")).To(Equal(work))
			Expect(gitIn(h.env.bareDir, "rev-parse", res.Commit+"^2")).To(Equal(upstream))
			Expect(gitIn(h.env.bareDir, "log", "--format=%s", "main.."+res.Branch)).NotTo(ContainSubstring("Apply remaining agent changes"))
		})

		It("refuses the submit when the merge stays unfinished", func() {
			svc, id := startMerge(nil)

			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitStopped))
			Expect(res.Message).To(MatchRegexp(`^Submit refused: in the agent's workspace a merge of origin/main \([0-9a-f]{12}\) is not committed`))
			msgs := kvarnMessages()
			Expect(msgs).To(HaveLen(2))
			Expect(msgs[1]).To(ContainSubstring(mergeFix))
			Expect(h.prCalls()).To(BeZero())
			Expect(pushedBranches()).To(BeZero())
			Expect(gitOK(workspace(0), "rev-parse", "-q", "--verify", "MERGE_HEAD")).To(BeTrue(), "the host does not end the merge")
		})
	})

	Describe("the push onto a pull request", func() {
		// openPR submits the agent's first commit and records the pull
		// request on the forge.
		openPR := func(svc *orchestrator.Service, id string) session.SubmitResultEvent {
			GinkgoHelper()
			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			h.env.forgeInst.mu.Lock()
			h.env.forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
				Ref: "1", State: "open", HeadBranch: res.Branch, HeadSHA: res.Commit, BaseBranch: "main",
				URL: "https://github.com/test/repo/pull/1",
			}
			h.env.forgeInst.mu.Unlock()
			h.settlesAs(id, session.StateAwaitingInput)
			return res
		}
		// pushByPerson pushes a commit onto branch, as a person does, and
		// moves the pull request's head to it.
		pushByPerson := func(branch string) string {
			GinkgoHelper()
			dir := filepath.Join(h.env.tmpDir, "person")
			gitIn(h.env.tmpDir, "clone", "-q", "-b", branch, h.env.bareDir, dir)
			sha := commitAs(dir, "person.txt", "person\n", "Add person", agentName, agentEmail)
			gitIn(dir, "push", "-q", "origin", branch)
			h.env.forgeInst.mu.Lock()
			h.env.forgeInst.pullRequests["1"].HeadSHA = sha
			h.env.forgeInst.mu.Unlock()
			return sha
		}

		It("pushes over a head that moved when the agent merged it", func() {
			var branch string
			onTurn(func(dir string, msg agent.UserMessage) {
				if msg.Text == "merge the branch" {
					gitIn(dir, "fetch", "-q", h.env.bareDir, branch)
					gitIn(dir, "-c", "user.name="+agentName, "-c", "user.email="+agentEmail, "-c", "commit.gpgsign=false",
						"merge", "-q", "--no-edit", "FETCH_HEAD")
					agentCommit(dir, "c.txt", "c\n", "Add c")
					return
				}
				agentCommit(dir, "a.txt", "a\n", "Add a")
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			first := openPR(svc, id)
			branch = first.Branch
			moved := pushByPerson(branch)

			h.turn(svc, id, "merge the branch")
			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDelivered))
			tip := gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+branch)
			Expect(tip).To(Equal(res.Commit))
			Expect(gitOK(h.env.bareDir, "merge-base", "--is-ancestor", moved, tip)).To(BeTrue())
		})

		It("refuses to push over a head that moved when the agent did not merge it", func() {
			onTurn(func(dir string, msg agent.UserMessage) {
				name := "a.txt"
				if msg.Text == "more" {
					name = "c.txt"
				}
				agentCommit(dir, name, "x\n", "Add "+name)
			}, nil)
			svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			first := openPR(svc, id)
			moved := pushByPerson(first.Branch)

			h.turn(svc, id, "more")
			res := h.finalResult(id, h.submitFor(svc, id))
			Expect(res.Outcome).To(Equal(session.SubmitDeliveryFailed))
			Expect(res.Message).To(ContainSubstring("moved during the run"))
			Expect(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+first.Branch)).To(Equal(moved))
		})
	})

	It("tells the agent the branch of the pull request a submit opened", func() {
		onTurn(func(dir string, msg agent.UserMessage) {
			agentCommit(dir, "a.txt", msg.Text+"\n", "Change a")
		}, nil)
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		res := h.finalResult(id, h.submitFor(svc, id))
		Expect(res.Outcome).To(Equal(session.SubmitDelivered))
		h.settlesAs(id, session.StateAwaitingInput)

		h.turn(svc, id, "next")
		received := h.env.chat.received()
		last := received[len(received)-1].Text
		Expect(last).To(HavePrefix("[Automatic message from kvarn"))
		Expect(last).To(ContainSubstring("origin/" + res.Branch))
		Expect(last).To(HaveSuffix("next"))
	})
})
