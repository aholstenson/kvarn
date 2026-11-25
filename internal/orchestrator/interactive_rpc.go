package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/observability/reqid"
	gitscm "github.com/aholstenson/kvarn/internal/scm/git"
	"github.com/aholstenson/kvarn/internal/session"
)

// maxMessageBytes bounds the text of one message. The message is recorded as
// an event, and an event's payload has a cap that has to leave room for the
// rest of the record.
const maxMessageBytes = 200 * 1024

// Bounds on the diff GetSessionDiff returns.
const (
	defaultSessionDiffBytes = 1 << 20
	maxSessionDiffBytes     = 16 << 20
)

// interactiveSession resolves the session an interactive session RPC names and
// authorizes the caller against its project, the same way GetSession and
// CancelJob do. A session that is not interactive is refused. The session is
// returned so the handler can check its state.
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
	if !sess.Interactive {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s is not an interactive session", sess.ID)
	}
	return sess, nil
}

// liveRun returns the run of a session that can take commands, or the reason
// it cannot. A session with no run in this process, which after a restart is
// every suspended one, gets its run built from the store; the run resumes the
// VM when a command needs it.
func (s *Service) liveRun(ctx context.Context, sess *session.Session) (*interactiveRun, error) {
	switch {
	case sess.State.IsTerminal():
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	case sess.State == session.StatePending:
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has not started yet; send the message once it runs", sess.ID)
	}
	if run := s.interactiveRunFor(sess.ID); run != nil {
		if run.closing() {
			return nil, connect.Errorf(connect.CodeUnavailable, "session %s is closing", sess.ID)
		}
		return run, nil
	}
	run, err := s.restoreRun(ctx, sess.ID)
	switch {
	case errors.Is(err, errSessionStarting):
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has not started yet; send the message once it runs", sess.ID)
	case errors.Is(err, errRunClosing):
		return nil, connect.Errorf(connect.CodeUnavailable, "session %s: the orchestrator is shutting down", sess.ID)
	case err != nil:
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s cannot be resumed on this orchestrator: %v", sess.ID, err)
	}
	return run, nil
}

// SendMessage records a user message and gives it to the session: into the
// running turn when one runs, or as the start of the next turn. The message is
// recorded before it is routed, so a retry with the same idempotency key finds
// it and changes nothing.
func (s *Service) SendMessage(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceSendMessageProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if len(req.Text) > maxMessageBytes {
		return nil, connect.Errorf(connect.CodeInvalidArgument,
			"message is %d bytes; the limit is %d", len(req.Text), maxMessageBytes)
	}
	if len(req.IdempotencyKey) > maxIdempotencyKeyLen {
		return nil, connect.Errorf(connect.CodeInvalidArgument,
			"idempotency key is %d bytes; the limit is %d", len(req.IdempotencyKey), maxIdempotencyKeyLen)
	}
	files, err := attachmentsFromProto(req.GetAttachments())
	if err != nil {
		return nil, invalidArgument(err)
	}
	if strings.TrimSpace(req.Text) == "" && len(files) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "message text is required")
	}
	files, err = attachment.Prepare(files)
	if err != nil {
		return nil, invalidArgument(err)
	}

	// A retry of a message that was already recorded is answered before the
	// session's state matters: the first send got through, and the client
	// only lost the answer.
	run, runErr := s.liveRun(ctx, sess)
	if runErr != nil && req.IdempotencyKey == "" {
		return nil, runErr
	}
	if runErr == nil {
		if err := s.checkPromptAttachments(ctx, files, true); err != nil {
			return nil, err
		}
	}

	seq, duplicate, err := s.recordMessage(ctx, sess.ID, runErr, session.UserMessage{
		Text:           req.Text,
		Attachments:    files,
		KeyID:          callerKeyID(ctx),
		IdempotencyKey: req.IdempotencyKey,
	})
	if err != nil {
		return nil, err
	}
	if duplicate {
		return &v1.SendMessageResponse{Sequence: seq, Duplicate: true}, nil
	}
	queued, err := run.sendMessage(context.WithoutCancel(ctx), seq, req.Text, files)
	if err != nil {
		return nil, connect.Errorf(connect.CodeUnavailable,
			"session %s is closing; the message was recorded but will not be answered", sess.ID)
	}
	return &v1.SendMessageResponse{Sequence: seq, Queued: queued}, nil
}

// recordMessage records msg unless the session cannot take it. A session
// that cannot take messages (runErr is set) only answers a duplicate: the
// message is looked up by its key and never recorded anew.
func (s *Service) recordMessage(ctx context.Context, sessionID string, runErr error, msg session.UserMessage) (int64, bool, error) {
	if runErr != nil {
		seq, found, err := s.findMessage(ctx, sessionID, msg.IdempotencyKey)
		if err != nil {
			return 0, false, err
		}
		if !found {
			return 0, false, runErr
		}
		return seq, true, nil
	}
	seq, duplicate, err := s.sessionMgr.AddUserMessage(ctx, sessionID, msg)
	if err != nil {
		return 0, false, connect.NewError(connect.CodeInternal, fmt.Errorf("record message: %w", err).Error())
	}
	return seq, duplicate, nil
}

// findMessage looks for the recorded message with the given idempotency key.
func (s *Service) findMessage(ctx context.Context, sessionID, key string) (int64, bool, error) {
	var after int64
	for {
		events, err := s.sessionMgr.ListEvents(ctx, sessionID, after, 500)
		if err != nil {
			return 0, false, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if len(events) == 0 {
			return 0, false, nil
		}
		for _, we := range events {
			if m, ok := we.Event.(session.UserMessageEvent); ok && m.IdempotencyKey == key {
				return we.Seq, true, nil
			}
			after = we.Seq
		}
	}
}

// InterruptSession stops the running turn. The session survives and waits
// for input.
func (s *Service) InterruptSession(ctx context.Context, req *v1.InterruptSessionRequest) (*v1.InterruptSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceInterruptSessionProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if sess.State == session.StateSuspended {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "session %s has no turn running", sess.ID)
	}
	run, err := s.liveRun(ctx, sess)
	if err != nil {
		return nil, err
	}
	if !run.interrupt() {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "session %s has no turn running", sess.ID)
	}
	return &v1.InterruptSessionResponse{PreviousState: string(sess.State)}, nil
}

// SubmitSession starts a submit of the session's work. It returns once the
// submit is accepted; its progress arrives on WatchSession.
func (s *Service) SubmitSession(ctx context.Context, req *v1.SubmitSessionRequest) (*v1.SubmitSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceSubmitSessionProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	// A suspended session resumes first, then submits.
	if sess.State != session.StateAwaitingInput && sess.State != session.StateSuspended {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s is %s; a submit needs it to wait for input", sess.ID, sess.State)
	}
	if sess.State == session.StateSuspended && s.isDraining() {
		return nil, errDrainingResume(sess.ID)
	}
	run, err := s.liveRun(ctx, sess)
	if err != nil {
		return nil, err
	}
	if err := run.requestSubmit(); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &v1.SubmitSessionResponse{PreviousState: string(sess.State)}, nil
}

// SuspendSession suspends a session that waits for input now, instead of
// when its idle timer runs out. It returns once the suspend is accepted; the
// state changes arrive on WatchSession.
func (s *Service) SuspendSession(ctx context.Context, req *v1.SuspendSessionRequest) (*v1.SuspendSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceSuspendSessionProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	resp := &v1.SuspendSessionResponse{PreviousState: string(sess.State)}
	switch {
	case sess.State.IsTerminal():
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	case sess.State == session.StateSuspended || sess.State == session.StateSuspending:
		return resp, nil
	case sess.State != session.StateAwaitingInput:
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s is %s; only a session that waits for input can be suspended", sess.ID, sess.State)
	}
	run := s.interactiveRunFor(sess.ID)
	if run == nil {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "session %s is not live on this orchestrator", sess.ID)
	}
	run.mu.Lock()
	busy := run.busy != activityIdle || run.hasWork()
	run.mu.Unlock()
	if busy {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has a turn or a submit to run; wait for it to end", sess.ID)
	}
	if run.requestSuspend(suspendReasonRequested) == nil {
		return nil, connect.Errorf(connect.CodeUnavailable, "session %s is closing", sess.ID)
	}
	return resp, nil
}

// ResumeSession gets a suspended session a VM again, so it is ready when its
// user sends the next message. It returns once the resume is accepted; the
// state changes arrive on WatchSession.
func (s *Service) ResumeSession(ctx context.Context, req *v1.ResumeSessionRequest) (*v1.ResumeSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceResumeSessionProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	resp := &v1.ResumeSessionResponse{PreviousState: string(sess.State)}
	switch {
	case sess.State.IsTerminal():
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	case sess.State == session.StatePending:
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "session %s has not started yet", sess.ID)
	case sess.State != session.StateSuspended && sess.State != session.StateSuspending:
		// Live or resuming already.
		return resp, nil
	}
	if s.isDraining() {
		return nil, errDrainingResume(sess.ID)
	}
	run, err := s.liveRun(ctx, sess)
	if err != nil {
		return nil, err
	}
	if err := run.push(runCommand{kind: commandResume, reason: resumeReasonRequested}); err != nil {
		return nil, connect.Errorf(connect.CodeUnavailable, "session %s is closing", sess.ID)
	}
	return resp, nil
}

// errDrainingResume refuses a call that would resume a session while the
// host drains. A message is still accepted; it runs once the session can
// resume.
func errDrainingResume(sessionID string) error {
	return connect.Errorf(connect.CodeUnavailable,
		"session %s is suspended and the host is draining; it resumes when the drain ends or after a restart, "+
			"and a message sent now is recorded and runs then", sessionID)
}

// EndSession closes an interactive session without delivering more. The
// session is completed once its run has wound down; this returns as soon as
// the close is signalled. A delivery already under way is left to finish,
// because it carries work the user submitted.
func (s *Service) EndSession(ctx context.Context, req *v1.EndSessionRequest) (*v1.EndSessionResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceEndSessionProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if sess.State.IsTerminal() {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	}
	if err := s.closeInteractive(ctx, sess, endCause(req.Reason), session.StateCompleted); err != nil {
		return nil, err
	}
	return &v1.EndSessionResponse{PreviousState: string(sess.State)}, nil
}

// closeInteractive closes an interactive session wherever it is: in the
// backlog, live on this orchestrator, or without a run here (suspended, or
// left by a process that is gone). cause is errSessionEnded or
// errJobCancelled, and final the state it is recorded as.
//
// A delivery under way is never stopped here, whichever the cause: it
// carries work the user submitted, and closing the session only stops the
// work that is not submitted yet. The delivery worker finishes it, also
// after a restart.
func (s *Service) closeInteractive(ctx context.Context, sess *session.Session, cause error, final session.State) error {
	log := reqid.LoggerFrom(ctx).With("session_id", sess.ID, "project", sess.ProjectName)
	message := cause.Error()
	if final == session.StateCompleted {
		message = endMessage(cause)
	}

	// A run can come into being while the session is closed: the dispatcher
	// claims a pending session, or a message restores a suspended one. Both
	// are held off until the close has decided, and the session is read
	// again under the locks, so the close either finds the run or knows that
	// none will start.
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	fresh, err := s.sessionMgr.Get(ctx, sess.ID)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if fresh.State.IsTerminal() {
		return connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", fresh.ID, fresh.State)
	}
	sess = fresh

	if sess.State == session.StatePending {
		moved, err := s.sessionMgr.TransitionPending(ctx, sess.ID, session.PendingTransition{State: final, Message: message})
		if err != nil {
			return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if moved {
			log.Info("queued interactive session closed", "state", final)
			return nil
		}
	}

	s.runningMu.Lock()
	job, ok := s.running[sess.ID]
	s.runningMu.Unlock()
	if ok {
		// The run records the final state and removes its work as it winds
		// down.
		job.cancel(cause)
		log.Info("interactive session closing", "state", final)
		return nil
	}

	s.removeInteractiveWork(ctx, sess.ID, "")
	if err := s.sessionMgr.UpdateState(ctx, sess.ID, final, message); err != nil {
		return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	log.Info("interactive session closed without a live run", "state", final)
	return nil
}

// GetSessionDiff returns the session's changes from its base commit to its
// newest checkpoint commit in the host clone. A live session and a suspended
// one answer the same way, without a VM.
func (s *Service) GetSessionDiff(ctx context.Context, req *v1.GetSessionDiffRequest) (*v1.GetSessionDiffResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceGetSessionDiffProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}

	var clonePath, base, checkpoint string
	if run := s.interactiveRunFor(sess.ID); run != nil {
		run.mu.Lock()
		if run.started {
			clonePath, base, checkpoint = run.clonePath, run.baseCommit, run.checkpoint
		}
		run.mu.Unlock()
	}
	if clonePath == "" {
		info, err := s.sessionMgr.GetSuspendInfo(ctx, sess.ID)
		if errors.Is(err, session.ErrSuspendInfoNotFound) {
			return nil, connect.Errorf(connect.CodeFailedPrecondition,
				"session %s has no work on this host yet", sess.ID)
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		clonePath, base, checkpoint = info.ClonePath, info.BaseCommit, info.CheckpointCommit
	}
	if checkpoint == "" {
		checkpoint = base
	}

	limit := int(req.MaxBytes)
	if limit <= 0 {
		limit = defaultSessionDiffBytes
	}
	limit = min(limit, maxSessionDiffBytes)
	// One byte more than the limit shows where the cut falls in a rune.
	diff, truncated, paths, err := gitscm.DiffCommitsLimited(ctx, clonePath, base, checkpoint, limit+1)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("diff the session's work: %w", err).Error())
	}
	if len(diff) > limit {
		cut := limit
		for cut > 0 && !utf8RuneStart(diff[cut]) {
			cut--
		}
		diff = diff[:cut]
		truncated = true
	}
	return &v1.GetSessionDiffResponse{
		BaseCommit:       base,
		CheckpointCommit: checkpoint,
		Diff:             diff,
		Truncated:        truncated,
		ChangedPaths:     paths,
	}, nil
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
	case session.BudgetEvent:
		return budgetEventToUpdate(e)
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
	case session.TurnOutcomeBudget:
		return v1.TurnOutcome_TURN_OUTCOME_BUDGET_REACHED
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
