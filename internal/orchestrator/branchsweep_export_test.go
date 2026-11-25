package orchestrator

import (
	"context"
	"time"
)

// SweepAbandonedBranchesForTest settles the abandoned branch records older
// than cutoff now, without the sweep loop.
func (s *Service) SweepAbandonedBranchesForTest(cutoff time.Time) {
	s.sweepAbandonedBranches(context.Background(), cutoff)
}
