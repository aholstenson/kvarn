package orchestrator_test

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	llms "github.com/aholstenson/llms-go"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/config/apikey"
	"github.com/aholstenson/kvarn/internal/orchestrator"
	"github.com/aholstenson/kvarn/internal/orchestrator/auth"
	"github.com/aholstenson/kvarn/internal/session"
)

var _ = Describe("Interactive session RPCs", func() {
	var (
		ctx            context.Context
		addr           string
		allowedSession string
		otherSession   string
		scopedToken    string
	)

	BeforeEach(func() {
		ctx = context.Background()
		apiKeyStore := &memAPIKeyStore{keys: map[string]*apikey.APIKey{}}
		scopedToken = addKey(apiKeyStore, "scoped", "allowed-project")

		mgr := session.NewManager(session.NewMemStore())
		s1, err := mgr.Create(ctx, session.CreateParams{
			ProjectName: "allowed-project", Prompt: "p", Mode: "auto", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		allowedSession = s1.ID
		s2, err := mgr.Create(ctx, session.CreateParams{
			ProjectName: "other-project", Prompt: "p", Mode: "auto", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		otherSession = s2.ID

		svc := orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			SessionMgr:  mgr,
			APIKeyStore: apiKeyStore,
			AuthEnabled: true,
		})
		addr = serveOrchestrator(svc, auth.NewInterceptor(apiKeyStore))
	})

	// calls runs every interactive RPC against one session id.
	calls := func(oc kvarnv1connect.OrchestratorServiceClient, id string) map[string]error {
		out := map[string]error{}
		_, out["SendMessage"] = oc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: id, Text: "hi", IdempotencyKey: "k"})
		_, out["InterruptSession"] = oc.InterruptSession(ctx, &v1.InterruptSessionRequest{SessionId: id})
		_, out["SubmitSession"] = oc.SubmitSession(ctx, &v1.SubmitSessionRequest{SessionId: id})
		_, out["SuspendSession"] = oc.SuspendSession(ctx, &v1.SuspendSessionRequest{SessionId: id})
		_, out["ResumeSession"] = oc.ResumeSession(ctx, &v1.ResumeSessionRequest{SessionId: id})
		_, out["EndSession"] = oc.EndSession(ctx, &v1.EndSessionRequest{SessionId: id})
		_, out["GetSessionDiff"] = oc.GetSessionDiff(ctx, &v1.GetSessionDiffRequest{SessionId: id})
		_, out["GetSessionFile"] = oc.GetSessionFile(ctx, &v1.GetSessionFileRequest{SessionId: id, Path: "a.txt"})
		_, out["GetSessionArtifact"] = oc.GetSessionArtifact(ctx, &v1.GetSessionArtifactRequest{SessionId: id, Path: "a.txt"})
		_, out["GetSessionPreview"] = oc.GetSessionPreview(ctx, &v1.GetSessionPreviewRequest{SessionId: id})
		_, out["RestartSessionPreview"] = oc.RestartSessionPreview(ctx, &v1.RestartSessionPreviewRequest{SessionId: id})
		return out
	}

	// watchDiff opens WatchSessionDiff and returns the error of its first
	// receive, which is where a server stream reports a refused call.
	watchDiff := func(oc kvarnv1connect.OrchestratorServiceClient, id string) error {
		stream, err := oc.WatchSessionDiff(ctx, &v1.WatchSessionDiffRequest{SessionId: id})
		if err != nil {
			return err
		}
		defer stream.Close()
		_, err = stream.Receive()
		return err
	}

	It("rejects requests without a token", func() {
		for name, err := range calls(client.NewOrchestrator(addr, ""), allowedSession) {
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated), name)
		}
		Expect(connect.CodeOf(watchDiff(client.NewOrchestrator(addr, ""), allowedSession))).To(Equal(connect.CodeUnauthenticated))
	})

	It("denies a session in a project outside the key's scope", func() {
		for name, err := range calls(client.NewOrchestrator(addr, scopedToken), otherSession) {
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), name)
		}
		Expect(connect.CodeOf(watchDiff(client.NewOrchestrator(addr, scopedToken), otherSession))).To(Equal(connect.CodePermissionDenied))
	})

	It("reports an unknown session as not found", func() {
		for name, err := range calls(client.NewOrchestrator(addr, scopedToken), "missing") {
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound), name)
		}
		Expect(connect.CodeOf(watchDiff(client.NewOrchestrator(addr, scopedToken), "missing"))).To(Equal(connect.CodeNotFound))
	})

	It("answers an authorized call on a session that has not started", func() {
		out := calls(client.NewOrchestrator(addr, scopedToken), allowedSession)
		for _, name := range []string{
			"SendMessage", "InterruptSession", "SubmitSession", "SuspendSession", "ResumeSession",
			"GetSessionDiff", "GetSessionFile", "GetSessionArtifact", "GetSessionPreview", "RestartSessionPreview",
		} {
			Expect(connect.CodeOf(out[name])).To(Equal(connect.CodeFailedPrecondition), name)
		}
		Expect(out["EndSession"]).NotTo(HaveOccurred(), "a queued session can be ended")
	})

	It("refuses an interactive job when the agent cannot hold a chat", func() {
		_, err := client.NewOrchestrator(addr, scopedToken).StartJob(ctx, &v1.StartJobRequest{
			Project: "allowed-project", Prompt: "do", Interactive: true,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnimplemented))
	})

	It("reports the interactive marker on GetSession", func() {
		resp, err := client.NewOrchestrator(addr, scopedToken).GetSession(ctx,
			&v1.GetSessionRequest{SessionId: allowedSession})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Interactive).To(BeTrue())
	})
})

var _ = Describe("Interactive session events on the wire", func() {
	It("carries every interactive event kind with its fields", func() {
		ctx := context.Background()
		mgr := session.NewManager(session.NewMemStore())
		sess, err := mgr.Create(ctx, session.CreateParams{
			ProjectName: "proj", Prompt: "p", Mode: "auto", Interactive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		id := sess.ID

		_, _, err = mgr.AddUserMessage(ctx, id, session.UserMessage{
			Text:           "use sqlite",
			Attachments:    []attachment.File{{Name: "a.txt", MediaType: "text/plain", Data: []byte("abc")}},
			KeyID:          "key-1",
			IdempotencyKey: "m1",
		})
		Expect(err).NotTo(HaveOccurred())
		for _, ev := range []session.Event{
			session.TurnEvent{SessionID: id, Phase: session.TurnStarted, Turn: 2},
			session.InputRequestedEvent{SessionID: id, Turn: 2, Question: "Which?", Choices: []string{"a", "b"}},
			session.TurnEvent{SessionID: id, Phase: session.TurnEnded, Turn: 2, Outcome: session.TurnOutcomeInputRequested},
			session.CheckpointEvent{SessionID: id, Turn: 2, Commit: "abc123", ChangedFiles: 3},
			session.LifecycleEvent{
				SessionID: id, Phase: session.LifecycleSuspended, Method: session.LifecycleMemorySnapshot,
				Duration: 1200 * time.Millisecond, Reason: "idle",
			},
			session.LifecycleEvent{
				SessionID: id, Phase: session.LifecycleResumed, Method: session.LifecycleCheckpoint,
				Duration: 9 * time.Second, Reason: "message", Error: "snapshot missing",
			},
		} {
			Expect(mgr.EmitEvent(ctx, id, ev)).To(Succeed())
		}

		addr := serveOrchestrator(orchestrator.NewServiceWithOpts(orchestrator.ServiceOpts{
			SessionMgr: mgr,
		}))
		resp, err := client.NewOrchestrator(addr, "").ListSessionEvents(ctx,
			&v1.ListSessionEventsRequest{SessionId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Events).To(HaveLen(7))

		msg := resp.Events[0].GetUserMessage()
		Expect(msg).NotTo(BeNil())
		Expect(msg.Text).To(Equal("use sqlite"))
		Expect(msg.SenderKeyId).To(Equal("key-1"))
		Expect(msg.IdempotencyKey).To(Equal("m1"))
		Expect(msg.Attachments).To(HaveLen(1))
		Expect(msg.Attachments[0].Name).To(Equal("a.txt"))
		Expect(msg.Attachments[0].Size).To(Equal(int64(3)))
		Expect(resp.Events[0].Sequence).To(Equal(int64(1)))

		started := resp.Events[1].GetTurn()
		Expect(started.Phase).To(Equal(v1.TurnPhase_TURN_PHASE_STARTED))
		Expect(started.Turn).To(Equal(int32(2)))

		asked := resp.Events[2].GetInputRequested()
		Expect(asked.Question).To(Equal("Which?"))
		Expect(asked.Choices).To(Equal([]string{"a", "b"}))
		Expect(asked.Turn).To(Equal(int32(2)))

		ended := resp.Events[3].GetTurn()
		Expect(ended.Phase).To(Equal(v1.TurnPhase_TURN_PHASE_ENDED))
		Expect(ended.Outcome).To(Equal(v1.TurnOutcome_TURN_OUTCOME_INPUT_REQUESTED))

		ckpt := resp.Events[4].GetCheckpoint()
		Expect(ckpt.Commit).To(Equal("abc123"))
		Expect(ckpt.ChangedFiles).To(Equal(int32(3)))
		Expect(ckpt.Turn).To(Equal(int32(2)))

		suspended := resp.Events[5].GetLifecycle()
		Expect(suspended.Phase).To(Equal(v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_SUSPENDED))
		Expect(suspended.Method).To(Equal(v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_MEMORY_SNAPSHOT))
		Expect(suspended.DurationMs).To(Equal(int64(1200)))
		Expect(suspended.Reason).To(Equal("idle"))

		resumed := resp.Events[6].GetLifecycle()
		Expect(resumed.Phase).To(Equal(v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_RESUMED))
		Expect(resumed.Method).To(Equal(v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_CHECKPOINT))
		Expect(resumed.Error).To(Equal("snapshot missing"))
	})
})

// slotPlanningAgent plans prompt files like an agent whose job model reads
// no images and whose interactive model does.
type slotPlanningAgent struct {
	*restoringAgent
}

func (a *slotPlanningAgent) PlanPromptAttachments(_ context.Context, candidates []attachment.File) ([]attachment.File, error) {
	return nil, fmt.Errorf("attachment %q cannot go into the prompt: %w", candidates[0].Name,
		&llms.InputError{Model: "test/text-only", Name: candidates[0].Name, Err: llms.ErrUnsupportedModality})
}

func (a *slotPlanningAgent) PlanInteractivePromptAttachments(_ context.Context, candidates []attachment.File) ([]attachment.File, error) {
	return candidates, nil
}

var _ = Describe("Prompt files of a chat", func() {
	It("are checked against the model of the chat, not the model of a job", func() {
		ctx := context.Background()
		env := newSuspendEnv()
		env.serviceAgent = &slotPlanningAgent{restoringAgent: env.agent}
		svc := env.boot(orchestrator.InteractivePolicy{}, nil)
		files := func() []*v1.Attachment {
			return []*v1.Attachment{{
				Name: "shot.png", MediaType: "image/png", Data: pngBytes(),
				Delivery: v1.AttachmentDelivery_ATTACHMENT_DELIVERY_PROMPT,
			}}
		}

		_, err := svc.StartJob(ctx, &v1.StartJobRequest{Project: "test-project", Prompt: "fix it", Attachments: files()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a job runs on the job model")

		resp, err := svc.StartJob(ctx, &v1.StartJobRequest{
			Project: "test-project", Prompt: "fix it", Interactive: true, Attachments: files(),
		})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() session.State {
			sess, _ := env.sessionMgr.Get(ctx, resp.SessionId)
			return sess.State
		}, "20s").Should(Equal(session.StateAwaitingInput))

		_, err = svc.SendMessage(ctx, &v1.SendMessageRequest{SessionId: resp.SessionId, Text: "and this", Attachments: files()})
		Expect(err).NotTo(HaveOccurred())
	})
})
