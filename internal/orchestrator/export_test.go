package orchestrator

import (
	"context"
	"time"
)

// SetDeliveryBackoffForTest replaces the wait between delivery attempts so
// specs can exercise retries without waiting out the real schedule. It
// returns a function that restores the previous schedule.
func SetDeliveryBackoffForTest(wait time.Duration) func() {
	prev := deliveryBackoff
	deliveryBackoff = func(int) time.Duration { return wait }
	return func() { deliveryBackoff = prev }
}

// SetPressureMinIdleForTest replaces how long a session must wait for input
// before capacity pressure may suspend it. It returns a function that
// restores the previous value.
func SetPressureMinIdleForTest(d time.Duration) func() {
	prev := pressureMinIdle
	pressureMinIdle = d
	return func() { pressureMinIdle = prev }
}

// SetShutdownTurnGraceForTest replaces how long a shutdown waits for an
// interrupted turn to end.
func SetShutdownTurnGraceForTest(d time.Duration) func() {
	prev := shutdownTurnGrace
	shutdownTurnGrace = d
	return func() { shutdownTurnGrace = prev }
}

// SweepSnapshotsForTest applies the snapshot retention and size cap now.
func (s *Service) SweepSnapshotsForTest() {
	s.sweepSnapshots(context.Background())
}

// SnapshotDirForTest is the directory a session's snapshot goes into.
func (s *Service) SnapshotDirForTest(sessionID string) string {
	return s.snapshotDir(sessionID)
}

// SetCARotateMarginForTest replaces how close to its end a VM's proxy CA may
// come before the session is cycled.
func SetCARotateMarginForTest(d time.Duration) func() {
	prev := caRotateMargin
	caRotateMargin = d
	return func() { caRotateMargin = prev }
}

// SetClaimHookForTest makes the dispatcher call hook after it claims a
// backlog entry and before it registers the entry's run.
func (s *Service) SetClaimHookForTest(hook func(sessionID string)) {
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	s.claimHook = hook
}

// SetDiffDebounceForTest replaces how long WatchSessionDiff waits for a burst
// of changes to end, and the longest it waits in all. It returns a function
// that restores the previous values.
func SetDiffDebounceForTest(debounce, maxDelay time.Duration) func() {
	prevDebounce, prevMax := diffDebounce, diffMaxDelay
	diffDebounce, diffMaxDelay = debounce, maxDelay
	return func() { diffDebounce, diffMaxDelay = prevDebounce, prevMax }
}

// SetPreviewRecheckForTest replaces the retry budget of the ready checks a
// resume from a memory snapshot runs. It returns a function that restores the
// previous budget.
func SetPreviewRecheckForTest(attempts int, interval time.Duration) func() {
	prevAttempts, prevInterval := previewRecheckAttempts, previewRecheckInterval
	previewRecheckAttempts, previewRecheckInterval = attempts, interval
	return func() { previewRecheckAttempts, previewRecheckInterval = prevAttempts, prevInterval }
}

// ReconcilePreviewsForTest corrects the preview records a stopped process
// left, as the orchestrator does at startup.
func (s *Service) ReconcilePreviewsForTest(ctx context.Context) error {
	return s.previews.Reconcile(ctx)
}

// SetPreviewReadyForTest replaces the retry budget of the ready checks of a
// preview's boot. It returns a function that restores the previous budget.
func SetPreviewReadyForTest(attempts int, interval time.Duration) func() {
	prevAttempts, prevInterval := previewReadyAttempts, previewReadyInterval
	previewReadyAttempts, previewReadyInterval = attempts, interval
	return func() { previewReadyAttempts, previewReadyInterval = prevAttempts, prevInterval }
}

// SetChatGitRefreshIntervalForTest replaces how long a refresh of a chat's
// git endpoint stays fresh. It returns a function that restores the previous
// value.
func SetChatGitRefreshIntervalForTest(d time.Duration) func() {
	prev := chatGitRefreshInterval
	chatGitRefreshInterval = d
	return func() { chatGitRefreshInterval = prev }
}
