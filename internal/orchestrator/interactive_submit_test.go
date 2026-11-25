package orchestrator_test

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/forge"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/session"
)

// chatHarness drives interactive sessions on a suspendEnv.
type chatHarness struct {
	ctx context.Context
	env *suspendEnv
}

func newChatHarness() *chatHarness {
	return &chatHarness{ctx: context.Background(), env: newSuspendEnv()}
}

func (h *chatHarness) session(id string) *session.Session {
	GinkgoHelper()
	sess, err := h.env.sessionMgr.Get(h.ctx, id)
	Expect(err).NotTo(HaveOccurred())
	return sess
}

func (h *chatHarness) state(id string) func() session.State {
	return func() session.State {
		sess, err := h.env.sessionMgr.Get(h.ctx, id)
		if err != nil {
			return ""
		}
		return sess.State
	}
}

func (h *chatHarness) message(id string) func() string {
	return func() string {
		sess, err := h.env.sessionMgr.Get(h.ctx, id)
		if err != nil {
			return ""
		}
		return sess.Message
	}
}

func (h *chatHarness) settlesAs(id string, state session.State) {
	GinkgoHelper()
	Eventually(h.state(id), "20s", "20ms").Should(Equal(state))
}

func (h *chatHarness) events(id string) []session.Event {
	GinkgoHelper()
	list, err := h.env.sessionMgr.ListEvents(h.ctx, id, 0, 10000)
	Expect(err).NotTo(HaveOccurred())
	out := make([]session.Event, len(list))
	for i, we := range list {
		out[i] = we.Event
	}
	return out
}

func (h *chatHarness) turns(id string, phase session.TurnPhase) []session.TurnEvent {
	var out []session.TurnEvent
	for _, e := range h.events(id) {
		if t, ok := e.(session.TurnEvent); ok && t.Phase == phase {
			out = append(out, t)
		}
	}
	return out
}

func (h *chatHarness) turnsEnded(id string) func() int {
	return func() int { return len(h.turns(id, session.TurnEnded)) }
}

func (h *chatHarness) start(svc *orchestrator.Service) string {
	GinkgoHelper()
	resp, err := svc.StartJob(h.ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "add a greeting", Interactive: true})
	Expect(err).NotTo(HaveOccurred())
	return resp.SessionId
}

func (h *chatHarness) startIdle(svc *orchestrator.Service) string {
	GinkgoHelper()
	id := h.start(svc)
	h.settlesAs(id, session.StateAwaitingInput)
	return id
}

func (h *chatHarness) send(svc *orchestrator.Service, id, text string) *v1.SendMessageResponse {
	GinkgoHelper()
	resp, err := svc.SendMessage(h.ctx, &v1.SendMessageRequest{SessionId: id, Text: text})
	Expect(err).NotTo(HaveOccurred())
	return resp
}

// turn sends a message and waits until its turn has ended and the session
// waits again.
func (h *chatHarness) turn(svc *orchestrator.Service, id, text string) {
	GinkgoHelper()
	before := h.turnsEnded(id)()
	h.send(svc, id, text)
	Eventually(h.turnsEnded(id), "20s").Should(BeNumerically(">", before))
	h.settlesAs(id, session.StateAwaitingInput)
}

func (h *chatHarness) submit(svc *orchestrator.Service, id string) {
	GinkgoHelper()
	_, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
	Expect(err).NotTo(HaveOccurred())
}

// pushedFiles lists the files of the newest commit on the forge's kvarn
// branch.
func (h *chatHarness) pushedFiles() []string {
	GinkgoHelper()
	branches := gitIn(h.env.bareDir, "for-each-ref", "--format=%(refname:short)", "refs/heads/kvarn")
	Expect(branches).NotTo(BeEmpty())
	branch := strings.Split(branches, "\n")[0]
	return strings.Split(gitIn(h.env.bareDir, "ls-tree", "--name-only", "refs/heads/"+branch), "\n")
}

func (h *chatHarness) prCalls() int {
	h.env.forgeInst.mu.Lock()
	defer h.env.forgeInst.mu.Unlock()
	return h.env.forgeInst.prCalls
}

var _ = Describe("Submitting a chat", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	It("fails a submit whose newest work cannot be stored", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.env.allSandboxes()[0].failExtract.Store(true)
		h.turn(svc, id, "add a farewell")

		h.submit(svc, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("the newest work could not be stored"))
		h.settlesAs(id, session.StateAwaitingInput)
		Expect(h.prCalls()).To(BeZero())
	})

	It("delivers a turn whose own checkpoint failed", func() {
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		sb := h.env.allSandboxes()[0]
		sb.failExtract.Store(true)
		h.turn(svc, id, "add a farewell")
		sb.failExtract.Store(false)

		h.submit(svc, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("Submitted"))
		Expect(h.pushedFiles()).To(ContainElements("turn1.txt", "turn2.txt"))
	})

	It("delivers the files the validation steps wrote", func() {
		h.env.commitFile("kvarn.yml", "version: 1\nvalidation:\n  required:\n    - name: Generate\n      run: echo generated > generated.txt\n")
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		h.submit(svc, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("Submitted"))
		Expect(h.pushedFiles()).To(ContainElements("turn1.txt", "generated.txt"))
		info, err := h.env.sessionMgr.GetSuspendInfo(h.ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(gitIn(info.ClonePath, "ls-tree", "--name-only", info.CheckpointCommit)).To(ContainSubstring("generated.txt"))
	})
})

var _ = Describe("Chat deliveries across a restart", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	comments := func() []string {
		h.env.forgeInst.mu.Lock()
		defer h.env.forgeInst.mu.Unlock()
		return append([]string(nil), h.env.forgeInst.comments...)
	}
	deliveries := func() int {
		rows, err := h.env.sessionMgr.ListDeliveries(h.ctx)
		Expect(err).NotTo(HaveOccurred())
		return len(rows)
	}

	It("finishes the delivery of a session the user ended", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(2 * time.Second))
		h.env.forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		h.submit(first, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("retrying"))

		_, err := first.EndSession(h.ctx, &v1.EndSessionRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		h.settlesAs(id, session.StateCompleted)
		stop(first)
		Expect(deliveries()).To(Equal(1), "the delivery outlives the process")
		Expect(comments()).To(BeEmpty())

		h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Eventually(comments, "20s").Should(HaveLen(1))
		Eventually(deliveries, "10s").Should(BeZero())
		Expect(h.session(id).State).To(Equal(session.StateCompleted))
	})

	It("drops an unreadable delivery of a chat and keeps the chat", func() {
		first := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(first)
		stop(first)
		h.settlesAs(id, session.StateSuspended)
		Expect(h.env.sessionMgr.SaveDelivery(h.ctx, &session.Delivery{
			SessionID: id, Plan: []byte("{not json"), NextAttemptAt: time.Now(), Deadline: time.Now().Add(time.Hour),
		})).To(Succeed())

		second := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		Expect(deliveries()).To(BeZero())
		Expect(h.session(id).State).To(Equal(session.StateSuspended))
		Expect(h.session(id).Message).To(ContainSubstring("submit again"))

		h.send(second, id, "keep going")
		Eventually(h.turnsEnded(id), "20s").Should(Equal(2))
		h.settlesAs(id, session.StateAwaitingInput)
	})
})

var _ = Describe("Closing a chat while it is dispatched", func() {
	It("finds the run that the dispatcher has just claimed", func() {
		h := newChatHarness()
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		claimed := make(chan string, 1)
		release := make(chan struct{})
		svc.SetClaimHookForTest(func(id string) {
			claimed <- id
			<-release
		})
		id := h.start(svc)
		Eventually(claimed, "10s").Should(Receive(Equal(id)))

		ended := make(chan error, 1)
		go func() {
			_, err := svc.EndSession(h.ctx, &v1.EndSessionRequest{SessionId: id})
			ended <- err
		}()
		Consistently(ended, "200ms").ShouldNot(Receive(), "the close waits for the claim to register its run")
		close(release)
		Eventually(ended, "10s").Should(Receive(BeNil()))

		h.settlesAs(id, session.StateCompleted)
		Consistently(h.state(id), "500ms").Should(Equal(session.StateCompleted))
		Expect(h.env.chat.received()).To(BeEmpty(), "no turn runs in a closed session")
		Expect(filepath.Join(h.env.jobsDir, "interactive", id)).NotTo(BeAnExistingFile())
	})
})

var _ = Describe("A chat delivery that fails after its push", func() {
	var h *chatHarness

	BeforeEach(func() {
		h = newChatHarness()
	})

	branches := func() []string {
		out := gitIn(h.env.bareDir, "for-each-ref", "--format=%(refname:short)", "refs/heads/kvarn")
		if out == "" {
			return nil
		}
		return strings.Split(out, "\n")
	}

	It("opens the pull request from a new branch on the next submit", func() {
		h.env.forgeInst.prErr = &forge.APIError{Op: "create PR", StatusCode: 422, Body: "head branch is protected"}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		h.submit(svc, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("opens one from a new branch"))
		h.settlesAs(id, session.StateAwaitingInput)
		Expect(branches()).To(HaveLen(1))
		first := branches()[0]
		abandoned, err := h.env.sessionMgr.ListAbandonedBranches(h.ctx, time.Now().Add(time.Second))
		Expect(err).NotTo(HaveOccurred())
		Expect(abandoned).To(HaveLen(1))
		Expect(abandoned[0].Branch).To(Equal(first))
		Expect(abandoned[0].Commit).To(Equal(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+first)))

		h.env.forgeInst.mu.Lock()
		h.env.forgeInst.prErr = nil
		h.env.forgeInst.mu.Unlock()
		Eventually(func() error {
			_, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
			return err
		}, "10s", "50ms").Should(Succeed())
		Eventually(func() string { return h.session(id).PullRequestURL }, "20s").ShouldNot(BeEmpty())
		Expect(branches()).To(ConsistOf(first, first+"-2"))
		h.env.forgeInst.mu.Lock()
		defer h.env.forgeInst.mu.Unlock()
		Expect(h.env.forgeInst.lastPROpts.HeadBranch).To(Equal(first + "-2"))
	})

	It("continues from the commit on the pull request on the next submit", func() {
		DeferCleanup(orchestrator.SetDeliveryBackoffForTest(2 * time.Second))
		h.env.retryWindow = time.Second
		h.env.forgeInst.commentErrs = []error{&forge.APIError{Op: "post comment", StatusCode: 502, Body: "bad gateway"}}
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)

		h.submit(svc, id)
		Eventually(h.message(id), "20s").Should(ContainSubstring("the next submit continues from it"))
		h.settlesAs(id, session.StateAwaitingInput)
		branch := branches()[0]
		head := gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+branch)
		h.env.forgeInst.mu.Lock()
		h.env.forgeInst.pullRequests["1"] = &forge.PullRequestDetails{
			Ref: "1", State: "open", HeadBranch: branch, HeadSHA: head, BaseBranch: "main",
			URL: "https://github.com/test/repo/pull/1",
		}
		h.env.forgeInst.mu.Unlock()

		h.turn(svc, id, "add a farewell")
		Eventually(func() error {
			_, err := svc.SubmitSession(h.ctx, &v1.SubmitSessionRequest{SessionId: id})
			return err
		}, "10s", "50ms").Should(Succeed())
		Eventually(h.message(id), "20s").Should(HavePrefix("Submitted"))
		Expect(gitIn(h.env.bareDir, "rev-parse", "refs/heads/"+branch+"^")).To(Equal(head))
		Expect(h.prCalls()).To(Equal(1))
	})
})

var _ = Describe("The diff of a chat", func() {
	It("is cut at the size asked for and lists every path", func() {
		h := newChatHarness()
		svc := h.env.boot(orchestrator.InteractivePolicy{}, nil)
		id := h.startIdle(svc)
		h.turn(svc, id, "add a farewell")

		resp, err := svc.GetSessionDiff(h.ctx, &v1.GetSessionDiffRequest{SessionId: id, MaxBytes: 40})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Truncated).To(BeTrue())
		Expect(len(resp.Diff)).To(BeNumerically("<=", 40))
		Expect(resp.ChangedPaths).To(ConsistOf("turn1.txt", "turn2.txt"))

		full, err := svc.GetSessionDiff(h.ctx, &v1.GetSessionDiffRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(full.Truncated).To(BeFalse())
		Expect(full.Diff).To(HavePrefix(resp.Diff))
	})
})
