package orchestrator_test

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("Interactive session diffs and files", func() {
	const (
		checkpointSource = v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT
		liveSource       = v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE
	)

	var (
		ctx context.Context
		env *suspendEnv
		svc *orchestrator.Service
	)

	BeforeEach(func() {
		ctx = context.Background()
		env = newSuspendEnv()
		DeferCleanup(orchestrator.SetDiffDebounceForTest(50*time.Millisecond, 300*time.Millisecond))
	})

	stateOf := func(id string) func() session.State {
		return func() session.State {
			sess, err := env.sessionMgr.Get(ctx, id)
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
	start := func() string {
		GinkgoHelper()
		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "add a greeting", Interactive: true})
		Expect(err).NotTo(HaveOccurred())
		return resp.SessionId
	}
	// workspace is the directory of the session's only VM.
	workspace := func() string {
		GinkgoHelper()
		sbs := env.allSandboxes()
		Expect(sbs).To(HaveLen(1))
		return sbs[0].workingDir
	}
	// startHeld starts a session whose first turn stays open until the
	// returned function is called. It returns once the turn has written
	// ready, a path in the workspace.
	startHeld := func(ready string) (string, func()) {
		GinkgoHelper()
		env.chat.hold = make(chan struct{})
		svc = env.boot(orchestrator.InteractivePolicy{}, nil)
		id := start()
		settlesAs(id, session.StateRunning)
		Eventually(func() string { return filepath.Join(workspace(), ready) }, "10s").Should(BeAnExistingFile())
		return id, func() { close(env.chat.hold) }
	}
	diff := func(id string, source v1.SessionContentSource) *v1.GetSessionDiffResponse {
		GinkgoHelper()
		resp, err := svc.GetSessionDiff(ctx, &v1.GetSessionDiffRequest{SessionId: id, Source: source})
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	suspendNow := func(id string) {
		GinkgoHelper()
		_, err := svc.SuspendSession(ctx, &v1.SuspendSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		settlesAs(id, session.StateSuspended)
	}

	Describe("GetSessionDiff", func() {
		It("reads the checkpoint by default and the live workspace when asked", func() {
			id, release := startHeld("turn1.txt")
			ws := workspace()

			cp := diff(id, v1.SessionContentSource_SESSION_CONTENT_SOURCE_UNSPECIFIED)
			Expect(cp.Source).To(Equal(checkpointSource))
			Expect(cp.CheckpointCommit).To(Equal(cp.BaseCommit), "no turn has finished yet")
			Expect(cp.ChangedPaths).To(BeEmpty())
			Expect(cp.Diff).To(BeEmpty())
			Expect(cp.Revision).NotTo(BeEmpty())
			Expect(cp.FallbackReason).To(BeEmpty())

			live := diff(id, liveSource)
			Expect(live.Source).To(Equal(liveSource))
			Expect(live.FallbackReason).To(BeEmpty())
			Expect(live.BaseCommit).To(Equal(cp.BaseCommit))
			Expect(live.ChangedPaths).To(Equal([]string{"turn1.txt"}))
			Expect(live.Diff).To(ContainSubstring("+++ b/turn1.txt"))
			Expect(live.Diff).To(ContainSubstring("add a greeting"))
			Expect(live.Revision).NotTo(Equal(cp.Revision))

			By("leaving the agent's index alone")
			Expect(gitIn(ws, "diff", "--cached", "--name-only")).To(BeEmpty())
			Expect(gitIn(ws, "status", "--porcelain")).To(Equal("?? turn1.txt"))

			By("giving the same content the same revision from either source")
			release()
			settlesAs(id, session.StateAwaitingInput)
			after := diff(id, checkpointSource)
			Expect(after.CheckpointCommit).NotTo(Equal(after.BaseCommit))
			Expect(after.ChangedPaths).To(Equal([]string{"turn1.txt"}))
			Expect(after.Revision).To(Equal(live.Revision))
		})

		It("cuts a live diff at the limit and keeps the paths complete", func() {
			env.chat.onTurn = func(dir string, _ agent.UserMessage) {
				_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte(strings.Repeat("ä", 200)+"\n"), 0o644)
				_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b\n"), 0o644)
			}
			id, _ := startHeld("b.txt")
			resp, err := svc.GetSessionDiff(ctx, &v1.GetSessionDiffRequest{SessionId: id, Source: liveSource, MaxBytes: 101})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Source).To(Equal(liveSource))
			Expect(resp.Truncated).To(BeTrue())
			Expect(len(resp.Diff)).To(BeNumerically("<=", 101))
			Expect(strings.ToValidUTF8(resp.Diff, "?")).To(Equal(resp.Diff), "the cut falls between runes")
			Expect(resp.ChangedPaths).To(ConsistOf("a.txt", "b.txt"))
		})

		It("falls back to the checkpoint when the session has no VM", func() {
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := start()
			settlesAs(id, session.StateAwaitingInput)
			suspendNow(id)

			resp := diff(id, liveSource)
			Expect(resp.Source).To(Equal(checkpointSource))
			Expect(resp.FallbackReason).To(ContainSubstring("suspended"))
			Expect(resp.ChangedPaths).To(Equal([]string{"turn1.txt"}))
			Expect(resp.Revision).NotTo(BeEmpty())

			file, err := svc.GetSessionFile(ctx, &v1.GetSessionFileRequest{SessionId: id, Path: "turn1.txt", Source: liveSource})
			Expect(err).NotTo(HaveOccurred())
			Expect(file.Source).To(Equal(checkpointSource))
			Expect(file.FallbackReason).To(ContainSubstring("suspended"))
			Expect(file.File.Exists).To(BeTrue())
			Expect(file.Revision).To(Equal(resp.Revision))
		})
	})

	Describe("after the agent merges its base branch", func() {
		var h *chatHarness

		BeforeEach(func() {
			h = &chatHarness{ctx: ctx, env: env}
			DeferCleanup(orchestrator.SetChatGitRefreshIntervalForTest(0))
		})

		// commitIn commits one file in the guest workspace dir as the agent.
		commitIn := func(dir, file string) {
			GinkgoHelper()
			Expect(os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0o644)).To(Succeed())
			gitIn(dir, "add", file)
			gitIn(dir, "-c", "user.name=kvarn", "-c", "user.email=kvarn@noreply", "-c", "commit.gpgsign=false",
				"commit", "-q", "-m", "Add "+file)
		}
		// startWork starts a chat whose first turn commits work.txt, and whose
		// turn "merge" fetches the base branch from the chat's git endpoint,
		// merges it and leaves wip.txt uncommitted.
		startWork := func() string {
			GinkgoHelper()
			var url string
			env.chat.onTurn = func(dir string, msg agent.UserMessage) {
				defer GinkgoRecover()
				if msg.Text != "merge" {
					commitIn(dir, "work.txt")
					return
				}
				gitIn(dir, "fetch", "-q", url, "+refs/heads/main:refs/remotes/origin/main")
				gitIn(dir, "-c", "user.name=kvarn", "-c", "user.email=kvarn@noreply", "-c", "commit.gpgsign=false",
					"merge", "-q", "--no-ff", "--no-edit", "refs/remotes/origin/main")
				Expect(os.WriteFile(filepath.Join(dir, "wip.txt"), []byte("wip\n"), 0o644)).To(Succeed())
			}
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := h.startIdle(svc)
			env.mu.Lock()
			handler := env.bootGit[0]
			env.mu.Unlock()
			Expect(handler).NotTo(BeNil())
			srv := httptest.NewServer(handler)
			DeferCleanup(srv.Close)
			url = srv.URL + "/repo.git"
			return id
		}

		It("shows only the work's own changes from either source", func() {
			id := startWork()
			base := diff(id, checkpointSource).BaseCommit
			env.commitFile("upstream.txt", "upstream\n")
			upstream := gitIn(env.bareDir, "rev-parse", "main")

			h.turn(svc, id, "merge")
			cp := diff(id, checkpointSource)
			Expect(cp.Source).To(Equal(checkpointSource))
			Expect(cp.BaseCommit).To(Equal(upstream), "the diff starts at the merged tip of the base branch")
			Expect(cp.BaseCommit).NotTo(Equal(base))
			Expect(cp.ChangedPaths).To(ConsistOf("work.txt", "wip.txt"))
			Expect(cp.Diff).NotTo(ContainSubstring("upstream.txt"))

			live := diff(id, liveSource)
			Expect(live.Source).To(Equal(liveSource))
			Expect(live.BaseCommit).To(Equal(upstream))
			Expect(live.ChangedPaths).To(ConsistOf("work.txt", "wip.txt"))
			Expect(live.Revision).To(Equal(cp.Revision))

			By("reading a file of the work still from the same checkpoint")
			f, err := svc.GetSessionFile(ctx, &v1.GetSessionFileRequest{SessionId: id, Path: "upstream.txt", IncludeBase: true})
			Expect(err).NotTo(HaveOccurred())
			Expect(f.File.Exists).To(BeTrue())
			Expect(f.BaseCommit).To(Equal(base), "a file read compares with the commit the session started from")
			Expect(f.Base.Exists).To(BeFalse())
		})

		It("starts at the session's first commit when there is no merge base", func() {
			id := startWork()
			base := diff(id, checkpointSource).BaseCommit
			info, err := env.sessionMgr.GetSuspendInfo(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			emptyTree := gitIn(info.ClonePath, "hash-object", "-t", "tree", "-w", "/dev/null")
			orphan := gitIn(info.ClonePath, "-c", "user.name=t", "-c", "user.email=t@t", "commit-tree", "-m", "unrelated", emptyTree)
			gitIn(info.ClonePath, "update-ref", "refs/namespaces/origin/refs/heads/main", orphan)

			cp := diff(id, checkpointSource)
			Expect(cp.BaseCommit).To(Equal(base))
			Expect(cp.ChangedPaths).To(ConsistOf("work.txt"))
			live := diff(id, liveSource)
			Expect(live.Source).To(Equal(liveSource))
			Expect(live.BaseCommit).To(Equal(base))
			Expect(live.ChangedPaths).To(ConsistOf("work.txt"))
		})
	})

	Describe("GetSessionFile", func() {
		BeforeEach(func() {
			env.commitFile("gone.txt", "bye\n")
			env.chat.onTurn = func(dir string, _ agent.UserMessage) {
				_ = os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644)
				_ = os.Remove(filepath.Join(dir, "gone.txt"))
				_ = os.Symlink("hello.txt", filepath.Join(dir, "link"))
				_ = os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755)
				_ = os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", 3000)), 0o644)
				_ = os.MkdirAll(filepath.Join(dir, "dir"), 0o755)
				_ = os.WriteFile(filepath.Join(dir, "dir", "a.txt"), []byte("a\n"), 0o644)
			}
		})

		read := func(id, path string, source v1.SessionContentSource, maxBytes int64) *v1.GetSessionFileResponse {
			GinkgoHelper()
			resp, err := svc.GetSessionFile(ctx, &v1.GetSessionFileRequest{
				SessionId: id, Path: path, Source: source, MaxBytes: maxBytes, IncludeBase: true,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Source).To(Equal(source))
			Expect(resp.Path).To(Equal(path))
			return resp
		}

		check := func(id string, source v1.SessionContentSource) {
			GinkgoHelper()
			modified := read(id, "hello.txt", source, 0)
			Expect(modified.File.Exists).To(BeTrue())
			Expect(modified.File.Mode).To(Equal(v1.FileMode_FILE_MODE_REGULAR))
			Expect(string(modified.File.Content)).To(Equal("hello world\n"))
			Expect(modified.Base.Exists).To(BeTrue())
			Expect(string(modified.Base.Content)).To(Equal("hello\n"))
			Expect(modified.Revision).NotTo(BeEmpty())

			deleted := read(id, "gone.txt", source, 0)
			Expect(deleted.File.Exists).To(BeFalse())
			Expect(deleted.Base.Exists).To(BeTrue())
			Expect(string(deleted.Base.Content)).To(Equal("bye\n"))

			link := read(id, "link", source, 0)
			Expect(link.File.Mode).To(Equal(v1.FileMode_FILE_MODE_SYMLINK))
			Expect(string(link.File.Content)).To(Equal("hello.txt"))
			Expect(link.Base.Exists).To(BeFalse())

			script := read(id, "run.sh", source, 0)
			Expect(script.File.Mode).To(Equal(v1.FileMode_FILE_MODE_EXECUTABLE))

			missing := read(id, "nope.txt", source, 0)
			Expect(missing.File.Exists).To(BeFalse())
			Expect(missing.Base.Exists).To(BeFalse())

			dir := read(id, "dir", source, 0)
			Expect(dir.File.Exists).To(BeFalse(), "a directory is not a file")
			Expect(string(read(id, "dir/a.txt", source, 0).File.Content)).To(Equal("a\n"))

			big := read(id, "big.txt", source, 100)
			Expect(big.File.Content).To(HaveLen(100))
			Expect(big.File.Size).To(Equal(int64(3000)))
			Expect(big.File.Truncated).To(BeTrue())
		}

		It("reads files from the live workspace and from the checkpoint", func() {
			id, release := startHeld("dir/a.txt")
			check(id, liveSource)
			release()
			settlesAs(id, session.StateAwaitingInput)
			check(id, checkpointSource)
		})

		It("refuses a path outside the repository", func() {
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := start()
			settlesAs(id, session.StateAwaitingInput)
			for _, path := range []string{"", "/etc/passwd", "../outside", "dir/../../x", "./hello.txt", "a//b", "dir/"} {
				_, err := svc.GetSessionFile(ctx, &v1.GetSessionFileRequest{SessionId: id, Path: path, Source: liveSource})
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "path %q", path)
			}
		})
	})

	Describe("GetSessionArtifact", func() {
		png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0x0d, 'I', 'H', 'D', 'R', 0xff}

		BeforeEach(func() {
			env.chat.onTurn = func(dir string, _ agent.UserMessage) {
				scratch := testScratchDir(dir)
				_ = os.MkdirAll(filepath.Join(scratch, "out"), 0o755)
				_ = os.WriteFile(filepath.Join(scratch, "out", "chart.png"), png, 0o644)
				_ = os.WriteFile(filepath.Join(scratch, "notes.txt"), []byte(strings.Repeat("n", 500)), 0o644)
				_ = os.Symlink(filepath.Join(dir, ".git", "HEAD"), filepath.Join(scratch, "leak"))
			}
		})

		artifact := func(id, path string, maxBytes int64) (*v1.GetSessionArtifactResponse, error) {
			return svc.GetSessionArtifact(ctx, &v1.GetSessionArtifactRequest{SessionId: id, Path: path, MaxBytes: maxBytes})
		}

		It("reads a scratch file from the running VM", func() {
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := start()
			settlesAs(id, session.StateAwaitingInput)

			resp, err := artifact(id, "out/chart.png", 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Path).To(Equal("out/chart.png"))
			Expect(resp.File.Exists).To(BeTrue())
			Expect(resp.File.Mode).To(Equal(v1.FileMode_FILE_MODE_REGULAR))
			Expect(resp.File.Content).To(Equal(png))
			Expect(resp.MediaType).To(Equal("image/png"))

			By("accepting the absolute path the agent names")
			resp, err = artifact(id, "/home/kvarn/scratch/out/chart.png", 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Path).To(Equal("out/chart.png"))
			Expect(resp.File.Content).To(Equal(png))

			By("cutting the content at the limit")
			resp, err = artifact(id, "notes.txt", 100)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.File.Content).To(HaveLen(100))
			Expect(resp.File.Size).To(Equal(int64(500)))
			Expect(resp.File.Truncated).To(BeTrue())
			Expect(resp.MediaType).To(Equal("text/plain"))

			By("reporting a missing file without an error")
			resp, err = artifact(id, "nope.txt", 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.File.Exists).To(BeFalse())
			Expect(resp.MediaType).To(BeEmpty())

			By("refusing a symlink out of the scratch directory")
			_, err = artifact(id, "leak", 0)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		})

		It("refuses a path outside the scratch directory", func() {
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := start()
			settlesAs(id, session.StateAwaitingInput)
			for _, path := range []string{"", "/etc/passwd", "../workspace/turn1.txt", "/home/kvarn/attachments/a.txt", "a//b"} {
				_, err := artifact(id, path, 0)
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "path %q", path)
			}
		})

		It("refuses a session without a running VM and does not resume it", func() {
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := start()
			settlesAs(id, session.StateAwaitingInput)
			suspendNow(id)

			_, err := artifact(id, "out/chart.png", 0)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err.Error()).To(ContainSubstring("suspended"))
			Consistently(stateOf(id), "300ms").Should(Equal(session.StateSuspended))
		})
	})

	Describe("WatchSessionDiff", func() {
		type received struct {
			msg *v1.GetSessionDiffResponse
			err error
		}

		watch := func(id string) <-chan received {
			GinkgoHelper()
			addr := serveOrchestrator(svc)
			sctx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			stream, err := client.NewOrchestrator(addr, "").WatchSessionDiff(sctx, &v1.WatchSessionDiffRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			out := make(chan received, 16)
			go func() {
				defer GinkgoRecover()
				defer close(out)
				for {
					msg, err := stream.Receive()
					if err != nil {
						out <- received{err: err}
						return
					}
					out <- received{msg: msg}
				}
			}()
			return out
		}
		next := func(ch <-chan received) *v1.GetSessionDiffResponse {
			GinkgoHelper()
			var r received
			Eventually(ch, "10s").Should(Receive(&r))
			Expect(r.err).NotTo(HaveOccurred())
			return r.msg
		}
		toolResult := func(id, agentID, tool string) {
			GinkgoHelper()
			Expect(env.sessionMgr.EmitEvent(ctx, id, session.AgentToolResultEvent{
				SessionID: id, AgentID: agentID, ToolID: tool, Result: "ok",
			})).To(Succeed())
		}

		It("sends the current diff, then a new one only when the content changes", func() {
			id, release := startHeld("turn1.txt")
			ws := workspace()
			ch := watch(id)

			first := next(ch)
			Expect(first.Source).To(Equal(liveSource))
			Expect(first.ChangedPaths).To(Equal([]string{"turn1.txt"}))

			By("following a sub-agent's command that changes a file")
			Expect(os.WriteFile(filepath.Join(ws, "extra.txt"), []byte("extra\n"), 0o644)).To(Succeed())
			toolResult(id, "sub-1", "exec_command")
			second := next(ch)
			Expect(second.ChangedPaths).To(ConsistOf("turn1.txt", "extra.txt"))
			Expect(second.Revision).NotTo(Equal(first.Revision))

			By("sending nothing when a tool changed nothing")
			toolResult(id, "", "write_file")
			Consistently(ch, "700ms").ShouldNot(Receive())

			By("not looking again after a tool that only reads")
			Expect(os.WriteFile(filepath.Join(ws, "late.txt"), []byte("late\n"), 0o644)).To(Succeed())
			toolResult(id, "", "read_file")
			Consistently(ch, "700ms").ShouldNot(Receive())

			By("looking again when the turn ends")
			release()
			third := next(ch)
			Expect(third.ChangedPaths).To(ConsistOf("turn1.txt", "extra.txt", "late.txt"))
			settlesAs(id, session.StateAwaitingInput)

			By("falling back to the checkpoint on suspend, with nothing new to send")
			suspendNow(id)
			Consistently(ch, "700ms").ShouldNot(Receive())
			resp := diff(id, liveSource)
			Expect(resp.Source).To(Equal(checkpointSource))
			Expect(resp.Revision).To(Equal(third.Revision))

			By("ending the stream when the session ends")
			_, err := svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			var r received
			Eventually(ch, "10s").Should(Receive(&r))
			Expect(errors.Is(r.err, io.EOF)).To(BeTrue(), "got %v", r.err)
		})

		It("shares one tracker between watchers and keeps each watcher's limit", func() {
			id, _ := startHeld("turn1.txt")
			small := func() <-chan received {
				addr := serveOrchestrator(svc)
				sctx, cancel := context.WithCancel(ctx)
				DeferCleanup(cancel)
				stream, err := client.NewOrchestrator(addr, "").WatchSessionDiff(sctx, &v1.WatchSessionDiffRequest{SessionId: id, MaxBytes: 20})
				Expect(err).NotTo(HaveOccurred())
				out := make(chan received, 4)
				go func() {
					defer GinkgoRecover()
					msg, err := stream.Receive()
					out <- received{msg: msg, err: err}
				}()
				return out
			}()
			full := next(watch(id))
			cut := next(small)
			Expect(full.Truncated).To(BeFalse())
			Expect(cut.Truncated).To(BeTrue())
			Expect(len(cut.Diff)).To(BeNumerically("<=", 20))
			Expect(cut.Revision).To(Equal(full.Revision))
			Expect(cut.ChangedPaths).To(Equal(full.ChangedPaths))
		})

		It("refuses a session that has finished", func() {
			svc = env.boot(orchestrator.InteractivePolicy{}, nil)
			id := start()
			settlesAs(id, session.StateAwaitingInput)
			_, err := svc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
			Expect(err).NotTo(HaveOccurred())
			settlesAs(id, session.StateCompleted)
			var r received
			Eventually(watch(id), "10s").Should(Receive(&r))
			Expect(connect.CodeOf(r.err)).To(Equal(connect.CodeFailedPrecondition))
		})
	})
})
