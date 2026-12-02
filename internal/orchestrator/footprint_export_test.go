package orchestrator

import (
	"context"
	"errors"

	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// ErrPreviewBootRecorded is what a preview boot returns after
// RecordPreviewBootsForTest has recorded its sandbox options.
var ErrPreviewBootRecorded = errors.New("preview sandbox options recorded")

// RecordPreviewBootsForTest makes each preview boot give its sandbox options
// to record and then fail with ErrPreviewBootRecorded. record runs while the
// boot holds its capacity lease, so a spec can compare the lease with the VM
// request without a VM.
func (s *Service) RecordPreviewBootsForTest(record func(sandbox.Opts)) {
	s.previewSandboxFactory = func(_ context.Context, opts sandbox.Opts) (previewBootSandbox, error) {
		record(opts)
		return nil, ErrPreviewBootRecorded
	}
}

// BootPreviewForTest boots a branch preview of ref in project through the
// real boot path.
func (s *Service) BootPreviewForTest(ctx context.Context, project, ref string) error {
	p := &preview.Preview{
		ID:      preview.ID(project, ref),
		Project: project,
		Ref:     ref,
		State:   preview.StateBooting,
	}
	_, err := s.bootPreview(ctx, p, preview.NewLogBuffer(64*1024))
	return err
}
