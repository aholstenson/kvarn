package orchestrator

import (
	"context"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/session"
)

// errInteractiveUnimplemented is what the interactive session RPCs return
// after their checks pass, until this orchestrator can run interactive
// sessions. The checks run first, so a caller learns about a missing session
// or a missing permission before it learns about the missing feature.
func errInteractiveUnimplemented(procedure string) error {
	return connect.Errorf(connect.CodeUnimplemented, "%s: interactive sessions are not supported yet", procedure)
}

// interactiveSession resolves the session an interactive session RPC names and
// authorizes the caller against its project, the same way GetSession and
// CancelJob do. The session is returned so the handler can check its state.
func (s *Service) interactiveSession(ctx context.Context, sessionID, procedure string) (*session.Session, error) {
	if s.sessionMgr == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "sessions not configured")
	}
	sess, err := s.sessionMgr.Get(ctx, sessionID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	}
	if err := s.authorizeProject(ctx, sess.ProjectName, procedure); err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *Service) SendMessage(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceSendMessageProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

func (s *Service) InterruptSession(ctx context.Context, req *v1.InterruptSessionRequest) (*v1.InterruptSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceInterruptSessionProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

func (s *Service) SubmitSession(ctx context.Context, req *v1.SubmitSessionRequest) (*v1.SubmitSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceSubmitSessionProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

func (s *Service) SuspendSession(ctx context.Context, req *v1.SuspendSessionRequest) (*v1.SuspendSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceSuspendSessionProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

func (s *Service) ResumeSession(ctx context.Context, req *v1.ResumeSessionRequest) (*v1.ResumeSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceResumeSessionProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

func (s *Service) EndSession(ctx context.Context, req *v1.EndSessionRequest) (*v1.EndSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceEndSessionProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

func (s *Service) GetSessionDiff(ctx context.Context, req *v1.GetSessionDiffRequest) (*v1.GetSessionDiffResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceGetSessionDiffProcedure
	if _, err := s.interactiveSession(ctx, req.SessionId, procedure); err != nil {
		return nil, err
	}
	return nil, errInteractiveUnimplemented(procedure)
}

// interactiveEventToUpdate converts the events only an interactive session
// emits into their wire form. It returns nil for any other event, so
// sessionEventToUpdate can hand it everything its own cases do not cover.
func interactiveEventToUpdate(e session.Event) *v1.SessionUpdate {
	switch e := e.(type) {
	case session.UserMessageEvent:
		return &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_UserMessage{
				UserMessage: &v1.UserMessage{
					Text:           e.Text,
					Attachments:    attachmentInfosToProto(e.Attachments),
					SenderKeyId:    e.KeyID,
					IdempotencyKey: e.IdempotencyKey,
				},
			},
		}
	case session.InputRequestedEvent:
		return &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_InputRequested{
				InputRequested: &v1.InputRequested{
					Turn:     int32(e.Turn),
					Question: e.Question,
					Choices:  e.Choices,
				},
			},
		}
	case session.TurnEvent:
		return &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_Turn{
				Turn: &v1.Turn{
					Phase:   sessionTurnPhaseToProto(e.Phase),
					Turn:    int32(e.Turn),
					Outcome: turnOutcomeToProto(e.Outcome),
					Error:   e.Error,
				},
			},
		}
	case session.LifecycleEvent:
		return &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_Lifecycle{
				Lifecycle: &v1.SessionLifecycle{
					Phase:      lifecyclePhaseToProto(e.Phase),
					Method:     lifecycleMethodToProto(e.Method),
					DurationMs: e.Duration.Milliseconds(),
					Reason:     e.Reason,
					Error:      e.Error,
				},
			},
		}
	case session.CheckpointEvent:
		return &v1.SessionUpdate{
			SessionId: e.SessionID,
			Event: &v1.SessionUpdate_Checkpoint{
				Checkpoint: &v1.Checkpoint{
					Turn:         int32(e.Turn),
					Commit:       e.Commit,
					ChangedFiles: int32(e.ChangedFiles),
				},
			},
		}
	default:
		return nil
	}
}

func sessionTurnPhaseToProto(p session.TurnPhase) v1.TurnPhase {
	switch p {
	case session.TurnStarted:
		return v1.TurnPhase_TURN_PHASE_STARTED
	case session.TurnEnded:
		return v1.TurnPhase_TURN_PHASE_ENDED
	default:
		return v1.TurnPhase_TURN_PHASE_UNSPECIFIED
	}
}

func turnOutcomeToProto(o session.TurnOutcome) v1.TurnOutcome {
	switch o {
	case session.TurnOutcomeReply:
		return v1.TurnOutcome_TURN_OUTCOME_REPLY
	case session.TurnOutcomeInputRequested:
		return v1.TurnOutcome_TURN_OUTCOME_INPUT_REQUESTED
	case session.TurnOutcomeInterrupted:
		return v1.TurnOutcome_TURN_OUTCOME_INTERRUPTED
	case session.TurnOutcomeFailed:
		return v1.TurnOutcome_TURN_OUTCOME_FAILED
	default:
		return v1.TurnOutcome_TURN_OUTCOME_UNSPECIFIED
	}
}

func lifecyclePhaseToProto(p session.LifecyclePhase) v1.SessionLifecyclePhase {
	switch p {
	case session.LifecycleSuspended:
		return v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_SUSPENDED
	case session.LifecycleResumed:
		return v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_RESUMED
	default:
		return v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_UNSPECIFIED
	}
}

func lifecycleMethodToProto(m session.LifecycleMethod) v1.SessionLifecycleMethod {
	switch m {
	case session.LifecycleMemorySnapshot:
		return v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_MEMORY_SNAPSHOT
	case session.LifecycleCheckpoint:
		return v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_CHECKPOINT
	default:
		return v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_UNSPECIFIED
	}
}
