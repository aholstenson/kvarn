package orchestrator

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/attachment"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// GetSessionArtifact returns one file from the scratch directory of the
// session's VM. The scratch directory is outside the workspace, so no
// checkpoint holds it: a session without a running VM is refused, never
// resumed, because a person looking at an old output should not start a VM.
func (s *Service) GetSessionArtifact(ctx context.Context, req *v1.GetSessionArtifactRequest) (*v1.GetSessionArtifactResponse, error) {
	const procedure = kvarnv1connect.OrchestratorServiceGetSessionArtifactProcedure
	sess, err := s.interactiveSession(ctx, req.SessionId, procedure)
	if err != nil {
		return nil, err
	}
	rel, err := sandbox.ScratchRelPath(req.Path)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	limit := clampLimit(req.MaxBytes, defaultSessionFileBytes, maxSessionFileBytes)

	sb, missing := s.liveSandbox(sess)
	if sb == nil {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s has no running VM to read its scratch directory from: %s", sess.ID, missing)
	}
	reader, ok := sb.(sandbox.ScratchReader)
	if !ok {
		return nil, connect.Errorf(connect.CodeFailedPrecondition,
			"session %s: the sandbox cannot read its scratch directory", sess.ID)
	}

	readCtx, cancel := context.WithTimeout(ctx, liveReadTimeout)
	defer cancel()
	f, err := reader.ReadScratchFile(readCtx, rel, limit)
	switch {
	case errors.Is(err, sandbox.ErrOutsideScratch):
		return nil, connect.NewError(connect.CodePermissionDenied, err.Error())
	case errors.Is(err, sandbox.ErrRunnerDisconnected), errors.Is(err, context.DeadlineExceeded):
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the session's VM did not answer: %w", err).Error())
	case err != nil:
		return nil, connect.NewError(connect.CodeInternal, err.Error())
	}

	resp := &v1.GetSessionArtifactResponse{Path: rel, File: &v1.SessionFile{}}
	if !f.Exists {
		return resp, nil
	}
	mode := v1.FileMode_FILE_MODE_REGULAR
	if f.Executable {
		mode = v1.FileMode_FILE_MODE_EXECUTABLE
	}
	resp.File = &v1.SessionFile{
		Exists:    true,
		Mode:      mode,
		Content:   f.Content,
		Size:      f.Size,
		Truncated: f.Truncated,
	}
	resp.MediaType = attachment.DetectMediaType(f.Content)
	return resp, nil
}
