package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/observability/reqid"
	"github.com/aholstenson/kvarn/internal/preview"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// previewWatchInterval is how often WatchPreview re-reads a preview's state.
// A boot moves through a handful of phases over minutes, so polling the
// store is both simpler and sufficient: there is no event stream to subscribe
// to, and the phases themselves come from the boot's session, which the client
// can watch directly if it wants every event.
const previewWatchInterval = time.Second

// previewLogTailLines is how much of a preview's output GetPreview returns.
const previewLogTailLines = 200

// StartPreview registers a preview of a ref and boots it.
func (s *Service) StartPreview(ctx context.Context, req *v1.StartPreviewRequest) (*v1.StartPreviewResponse, error) {
	if err := s.authorizeProject(ctx, req.Project, kvarnv1connect.OrchestratorServiceStartPreviewProcedure); err != nil {
		return nil, err
	}
	if err := validatePreviewTarget(req.Project, req.Ref); err != nil {
		return nil, err
	}

	p, err := s.previews.Register(ctx, req.Project, req.Ref, previewOrigin{PR: req.Pr})
	if err != nil {
		return nil, previewConnectError(err)
	}

	// Discarding before the boot rather than skipping the restore inside it: a
	// preview whose saved state no longer restores should come up clean and stay
	// that way, not come up clean and then be captured over the archive that was
	// already unusable.
	if req.Fresh {
		s.previews.ResetState(ctx, p.ID)
	}

	if _, err := s.previews.EnsureNow(ctx, p.ID); err != nil {
		return nil, previewConnectError(err)
	}

	if req.Wait {
		p, err = s.awaitPreview(ctx, p.ID)
		if err != nil {
			return nil, previewConnectError(err)
		}
	} else if updated, err := s.previews.Get(ctx, p.ID); err == nil {
		p = updated
	}

	reqid.LoggerFrom(ctx).Info("preview start requested",
		"project", req.Project, "ref", req.Ref, "state", p.State)

	return &v1.StartPreviewResponse{Preview: previewToProto(p)}, nil
}

// awaitPreview blocks until the preview stops booting, so `--wait` returns a
// preview that is either serving or has said why it is not.
func (s *Service) awaitPreview(ctx context.Context, id string) (*preview.Preview, error) {
	ticker := time.NewTicker(previewWatchInterval)
	defer ticker.Stop()
	for {
		p, err := s.previews.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if p.State != preview.StateBooting {
			return p, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// StopPreview takes a preview's VM down, and forgets the preview entirely when
// the request asks for it.
func (s *Service) StopPreview(ctx context.Context, req *v1.StopPreviewRequest) (*v1.StopPreviewResponse, error) {
	if err := s.authorizeProject(ctx, req.Project, kvarnv1connect.OrchestratorServiceStopPreviewProcedure); err != nil {
		return nil, err
	}
	if err := validatePreviewTarget(req.Project, req.Ref); err != nil {
		return nil, err
	}

	id := preview.ID(req.Project, req.Ref)
	p, err := s.previews.Get(ctx, id)
	if err != nil {
		return nil, previewConnectError(err)
	}

	if req.Remove {
		if err := s.previews.Remove(ctx, id); err != nil {
			return nil, previewConnectError(err)
		}
		// The record is gone; report it as it was last seen, stopped.
		p.State = preview.StateStopped
		return &v1.StopPreviewResponse{Preview: previewToProto(p)}, nil
	}

	stop := s.previews.Stop
	if req.SkipState {
		stop = s.previews.StopWithoutState
	}
	if err := stop(ctx, id, "stopped by request"); err != nil {
		return nil, previewConnectError(err)
	}
	if updated, err := s.previews.Get(ctx, id); err == nil {
		p = updated
	}
	return &v1.StopPreviewResponse{Preview: previewToProto(p)}, nil
}

// ListPreviews returns the previews the caller may see.
func (s *Service) ListPreviews(ctx context.Context, req *v1.ListPreviewsRequest) (*v1.ListPreviewsResponse, error) {
	// A listing filtered to one project is authorized against it; an unfiltered
	// one is filtered down to what the caller's key covers, so a scoped key
	// never learns another project's branch names from the preview list.
	if req.Project != "" {
		if err := s.authorizeProject(ctx, req.Project, kvarnv1connect.OrchestratorServiceListPreviewsProcedure); err != nil {
			return nil, err
		}
	}

	previews, err := s.previews.List(ctx)
	if err != nil {
		return nil, previewConnectError(err)
	}

	out := make([]*v1.Preview, 0, len(previews))
	for _, p := range previews {
		if req.Project != "" && p.Project != req.Project {
			continue
		}
		if req.Project == "" {
			if err := s.authorizeProject(ctx, p.Project, kvarnv1connect.OrchestratorServiceListPreviewsProcedure); err != nil {
				continue
			}
		}
		out = append(out, previewToProto(p))
	}
	return &v1.ListPreviewsResponse{Previews: out}, nil
}

// GetPreview returns one preview plus the tail of its output.
//
// A request that names a session reads the preview that chat serves. It must
// still name the chat's project, which is what it is authorized against.
func (s *Service) GetPreview(ctx context.Context, req *v1.GetPreviewRequest) (*v1.GetPreviewResponse, error) {
	if err := s.authorizeProject(ctx, req.Project, kvarnv1connect.OrchestratorServiceGetPreviewProcedure); err != nil {
		return nil, err
	}
	var id string
	if req.SessionId != "" {
		if req.Project == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "project is required")
		}
		id = preview.SessionPreviewID(req.SessionId)
	} else {
		if err := validatePreviewTarget(req.Project, req.Ref); err != nil {
			return nil, err
		}
		id = preview.ID(req.Project, req.Ref)
	}

	p, err := s.previews.Get(ctx, id)
	if err != nil {
		return nil, previewConnectError(err)
	}
	if p.Project != req.Project {
		// The key was authorized for the project the request named, not for
		// the one the chat belongs to.
		return nil, previewConnectError(preview.ErrNotFound)
	}

	return &v1.GetPreviewResponse{
		Preview: previewToProto(p),
		Logs:    s.previews.Logs(id, previewLogTailLines),
	}, nil
}

// WatchPreview streams a preview's state until it stops changing or the client
// goes away.
func (s *Service) WatchPreview(ctx context.Context, req *v1.WatchPreviewRequest, stream kvarnv1connect.OrchestratorServiceWatchPreviewServerStream) error {
	if err := s.authorizeProject(ctx, req.Project, kvarnv1connect.OrchestratorServiceWatchPreviewProcedure); err != nil {
		return err
	}
	if err := validatePreviewTarget(req.Project, req.Ref); err != nil {
		return err
	}

	id := preview.ID(req.Project, req.Ref)
	ticker := time.NewTicker(previewWatchInterval)
	defer ticker.Stop()

	var lastState preview.State
	var lastPhase string
	for {
		p, err := s.previews.Get(ctx, id)
		if err != nil {
			return previewConnectError(err)
		}
		phase := s.previewPhase(ctx, p)

		if p.State != lastState || phase != lastPhase {
			if err := stream.Send(&v1.PreviewUpdate{Preview: previewToProto(p), Phase: phase}); err != nil {
				return err
			}
			lastState, lastPhase = p.State, phase
		}

		// Booting is the only state that resolves on its own; anything else is
		// where the preview will stay until somebody acts on it.
		if p.State != preview.StateBooting {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// ResetPreviewState drops a preview's saved state. The preview keeps its
// record, its hostnames and its place in the world; only what it was holding
// goes away, so the next boot comes up as if nothing had ever run there.
func (s *Service) ResetPreviewState(ctx context.Context, req *v1.ResetPreviewStateRequest) (*v1.ResetPreviewStateResponse, error) {
	if err := s.authorizeProject(ctx, req.Project, kvarnv1connect.OrchestratorServiceResetPreviewStateProcedure); err != nil {
		return nil, err
	}
	if err := validatePreviewTarget(req.Project, req.Ref); err != nil {
		return nil, err
	}

	id := preview.ID(req.Project, req.Ref)
	if _, err := s.previews.Get(ctx, id); err != nil {
		return nil, previewConnectError(err)
	}

	// A preview that is running would capture over whatever this deletes the
	// moment it stops, so the reset would silently not have happened.
	if s.previews.IsLive(id) {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			"this preview is running; stop it with `kvarn preview down --no-state` before resetting its state")
	}

	s.previews.ResetState(ctx, id)

	p, err := s.previews.Get(ctx, id)
	if err != nil {
		return nil, previewConnectError(err)
	}
	reqid.LoggerFrom(ctx).Info("preview state reset", "preview", id)
	return &v1.ResetPreviewStateResponse{Preview: previewToProto(p)}, nil
}

// PrunePreviewState runs the state sweep by hand. It is the same work the
// periodic sweeper does, for an operator who wants the disk back now rather
// than at the next tick.
func (s *Service) PrunePreviewState(ctx context.Context, req *v1.PrunePreviewStateRequest) (*v1.PrunePreviewStateResponse, error) {
	// Pruning is host-wide rather than per-project, so it is an operator action
	// and is authorized as one.
	if err := s.authorizeHost(ctx, kvarnv1connect.OrchestratorServicePrunePreviewStateProcedure); err != nil {
		return nil, err
	}
	if !s.previews.enabled() {
		return nil, previewConnectError(ErrPreviewsDisabled)
	}

	retention := s.previews.policy.StateRetention
	if req.OlderThan != "" {
		d, err := time.ParseDuration(req.OlderThan)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("older_than: %w", err).Error())
		}
		if d <= 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				"older_than must be greater than zero")
		}
		retention = d
	}

	report, err := s.previews.pruneState(retention)
	if err != nil {
		return nil, previewConnectError(err)
	}
	reqid.LoggerFrom(ctx).Info("preview state pruned",
		"archives", report.Removed, "bytes", report.BytesFreed, "retention", retention)
	return &v1.PrunePreviewStateResponse{
		Removed:    int32(report.Removed),
		BytesFreed: report.BytesFreed,
	}, nil
}

// previewPhase is the human-readable step a booting preview is on, read from
// the session its boot reports through.
func (s *Service) previewPhase(ctx context.Context, p *preview.Preview) string {
	// A preview writing its state out still carries the session of the boot that
	// brought it up, whose last word was "ready"; its own state is the truthful
	// answer until the capture finishes.
	if p.State == preview.StateStopping || p.SessionID == "" || s.sessionMgr == nil {
		return previewPhaseFallback(p.State)
	}
	sess, err := s.sessionMgr.Get(ctx, p.SessionID)
	if err != nil || sess == nil {
		return previewPhaseFallback(p.State)
	}
	if sess.Message != "" {
		return sess.Message
	}
	return previewPhaseLabel(sess.State)
}

// validatePreviewTarget checks the two fields every preview RPC identifies a
// preview by.
func validatePreviewTarget(project, ref string) error {
	if project == "" {
		return connect.NewError(connect.CodeInvalidArgument, "project is required")
	}
	if ref == "" {
		return connect.NewError(connect.CodeInvalidArgument, "ref is required")
	}
	return nil
}

// previewConnectError maps the manager's errors onto RPC codes.
func previewConnectError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, preview.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err.Error()).WithCause(err)
	case errors.Is(err, ErrPreviewsDisabled):
		return connect.NewError(connect.CodeUnimplemented, err.Error()).WithCause(err)
	case errors.Is(err, ErrAtCapacity):
		return connect.NewError(connect.CodeResourceExhausted, err.Error()).WithCause(err)
	case errors.Is(err, ErrPreviewDraining):
		return connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
	case errors.Is(err, preview.ErrHostTaken):
		return connect.NewError(connect.CodeAlreadyExists, err.Error()).WithCause(err)
	case errors.Is(err, ErrSessionPreview):
		return connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	default:
		var connectErr *connect.Error
		if errors.As(err, &connectErr) {
			return err
		}
		return connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
}

// previewToProto renders a preview for the wire.
func previewToProto(p *preview.Preview) *v1.Preview {
	if p == nil {
		return nil
	}
	out := &v1.Preview{
		Id:        p.ID,
		Project:   p.Project,
		Ref:       p.Ref,
		State:     string(p.State),
		SessionId: p.SessionID,
		Error:     p.Error,
		Url:       p.PrimaryURL(),
	}
	for _, site := range p.Sites {
		out.Sites = append(out.Sites, &v1.PreviewSite{
			Name: site.Name,
			Host: site.Host,
			Port: uint32(site.Port),
			Url:  "https://" + site.Host,
		})
	}
	if !p.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(p.CreatedAt)
	}
	if !p.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(p.UpdatedAt)
	}
	if !p.StartedAt.IsZero() {
		out.StartedAt = timestamppb.New(p.StartedAt)
	}
	if !p.LastRequestAt.IsZero() {
		out.LastRequestAt = timestamppb.New(p.LastRequestAt)
	}
	if !p.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(p.ExpiresAt)
	}
	if !p.StateSavedAt.IsZero() {
		out.StateSavedAt = timestamppb.New(p.StateSavedAt)
	}
	out.StateBytes = p.StateBytes
	out.StateError = p.StateError
	out.InteractiveSessionId = p.InteractiveSessionID
	return out
}
