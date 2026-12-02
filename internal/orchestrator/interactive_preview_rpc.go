package orchestrator

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/session"
)

// The RPCs here let a person do what the agent's preview tool does: read
// where the chat's preview is and restart its serve steps. Both go through
// chatPreviewControl, so a restart from a person and one from the agent are
// the same bring-up, with the same events and the same serialization.

// GetSessionPreview reports where the preview of a chat is. A chat without a
// live run in this process reports what its record holds, and is not resumed.
func (s *Service) GetSessionPreview(ctx context.Context, req *v1.GetSessionPreviewRequest) (*v1.GetSessionPreviewResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceGetSessionPreviewProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if sess.PreviewDecision != session.PreviewOn {
		return nil, errNoChatPreview(sess.ID)
	}
	if run := s.interactiveRunFor(sess.ID); run != nil && !run.closing() {
		st, err := chatPreviewControl{r: run}.Status(ctx)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		return &v1.GetSessionPreviewResponse{Preview: previewStatusToProto(st)}, nil
	}
	return &v1.GetSessionPreviewResponse{Preview: s.storedChatPreviewStatus(ctx, sess.ID)}, nil
}

// RestartSessionPreview starts the serve steps of a live chat's preview
// again and waits for the ready checks. A suspended chat is refused instead
// of resumed: a resume brings the preview back by itself, so a resume only
// to restart it would do the work twice.
func (s *Service) RestartSessionPreview(ctx context.Context, req *v1.RestartSessionPreviewRequest) (*v1.RestartSessionPreviewResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceRestartSessionPreviewProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	if sess.PreviewDecision != session.PreviewOn {
		return nil, errNoChatPreview(sess.ID)
	}
	switch {
	case sess.State.IsTerminal():
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has already finished (%s)", sess.ID, sess.State)
	case sess.State == session.StatePending:
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "session %s has not started yet", sess.ID)
	case sess.State == session.StateSuspended || sess.State == session.StateSuspending || sess.State == session.StateResuming:
		return nil, errPreviewNotLive(sess.ID, string(sess.State))
	}
	run := s.interactiveRunFor(sess.ID)
	if run == nil {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s is not live on this orchestrator", sess.ID)
	}
	if run.closing() {
		return nil, connect.Errorf(connect.CodeUnavailable, "session %s is closing", sess.ID)
	}
	run.mu.Lock()
	suspended, live := run.suspended, run.sandbox != nil
	run.mu.Unlock()
	if suspended || !live {
		return nil, errPreviewNotLive(sess.ID, string(session.StateSuspended))
	}
	if !run.servesPreview() {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"the preview of session %s has no addresses on this boot; its events say why", sess.ID)
	}

	st, err := chatPreviewControl{r: run}.Restart(ctx)
	switch {
	case err == nil:
		return &v1.RestartSessionPreviewResponse{Preview: previewStatusToProto(st)}, nil
	case ctx.Err() != nil:
		return nil, connect.NewError(connect.CodeDeadlineExceeded, err.Error()).WithCause(err)
	case errors.Is(err, errRunClosing):
		return nil, connect.Errorf(connect.CodeUnavailable, "session %s is closing", sess.ID)
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
}

// errNoChatPreview refuses a preview call on a chat that serves no preview.
func errNoChatPreview(sessionID string) error {
	return connect.Errorf(connect.CodeFailedPrecondition, "session %s serves no preview", sessionID)
}

// errPreviewNotLive refuses a restart of a chat that has no VM now.
func errPreviewNotLive(sessionID, state string) error {
	return connect.Errorf(connect.CodeFailedPrecondition,
		"session %s is %s, so its preview has no VM to restart on; a restart does not resume the session. "+
			"Resume it (kvarn chat resume %s) or open a preview URL, and the preview starts again by itself",
		sessionID, state, sessionID)
}

// storedChatPreviewStatus is the status of a chat preview that this process
// does not serve: the addresses and the last failure come from the record,
// and nothing serves, whatever the record says, because the serve steps need
// a live run here.
func (s *Service) storedChatPreviewStatus(ctx context.Context, sessionID string) *v1.SessionPreviewStatus {
	out := &v1.SessionPreviewStatus{State: v1.SessionPreviewState_SESSION_PREVIEW_STATE_STOPPED}
	p, err := s.previews.Get(ctx, preview.SessionPreviewID(sessionID))
	if err != nil {
		return out
	}
	for _, site := range p.Sites {
		out.Sites = append(out.Sites, &v1.SessionPreviewSite{Name: site.Name, Url: "https://" + site.Host})
	}
	if p.State == preview.StateFailed {
		out.State = v1.SessionPreviewState_SESSION_PREVIEW_STATE_FAILED
		out.Error = p.Error
	}
	return out
}

// previewStatusToProto converts the status the agent's preview tool reads
// into its wire form.
func previewStatusToProto(st agent.PreviewStatus) *v1.SessionPreviewStatus {
	out := &v1.SessionPreviewStatus{
		State: sessionPreviewStateToProto(session.PreviewEventState(st.State)),
		Error: st.Error,
	}
	for _, site := range st.Sites {
		out.Sites = append(out.Sites, &v1.SessionPreviewSite{Name: site.Name, Url: site.URL})
	}
	for _, proc := range st.Processes {
		out.Processes = append(out.Processes, &v1.SessionPreviewProcess{
			Name: proc.Name, Running: proc.Running, ExitCode: proc.ExitCode,
		})
	}
	return out
}
