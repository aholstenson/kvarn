package orchestrator

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"github.com/aholstenson/kvarn/internal/orchestrator/scheduler"
	"github.com/aholstenson/kvarn/internal/session"
)

// InteractivePolicy is how the orchestrator handles interactive sessions that
// wait for their user. Zero fields turn each part off, except SnapshotDir.
type InteractivePolicy struct {
	// IdleSuspend suspends a session that has waited for input this long.
	// Zero never suspends on idle.
	IdleSuspend time.Duration
	// SnapshotDir holds the memory snapshots of suspended sessions, one
	// directory per session. It must survive a restart and must not be the
	// temp directory, which the VM provider sweeps at startup. Empty uses
	// <jobs dir>/snapshots.
	SnapshotDir string
	// SnapshotRetention deletes a snapshot this long after it was made. The
	// session then resumes from its checkpoint. Zero keeps snapshots.
	SnapshotRetention time.Duration
	// MaxSnapshotBytes caps the disk all snapshots use together. The oldest
	// go first; their sessions resume from their checkpoints. Zero is no cap.
	MaxSnapshotBytes int64
}

// pressureMinIdle is how long a session must have waited for input before
// capacity pressure suspends it. A user who just got an answer is probably
// typing the next message.
var pressureMinIdle = 30 * time.Second

// caRotateMargin is how close to its end the egress proxy CA of a live VM may
// come before the session is suspended and resumed when it next waits. A
// resume gives the VM a new CA when the old one has less than half its life
// left, and the guest rejects every TLS connection after the CA has ended.
var caRotateMargin = 6 * time.Hour

// shutdownTurnGrace is how long a shutdown waits for interrupted turns to end
// before it suspends the sessions that are idle.
var shutdownTurnGrace = 5 * time.Second

// shutdownSuspendParallel is how many sessions a shutdown suspends at once.
const shutdownSuspendParallel = 3

// snapshotSweepInterval is how often snapshots are checked against the
// retention and the size cap.
const snapshotSweepInterval = time.Minute

// pressureState is the last time a request waited for capacity that an idle
// interactive session could give back.
type pressureState struct {
	mu       sync.Mutex
	need     scheduler.Request
	waiting  bool
	inFlight bool
}

// startInteractivePolicy starts the loop that applies the idle policy, the
// capacity pressure and the snapshot limits for the service's whole life.
func (s *Service) startInteractivePolicy() {
	tick := s.interactive.IdleSuspend / 4
	tick = min(max(tick, 50*time.Millisecond), 15*time.Second)
	go func() {
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		lastSweep := time.Time{}
		for {
			select {
			case <-s.shutdownCtx.Done():
				return
			case <-ticker.C:
			}
			s.applyIdlePolicy(time.Now())
			s.checkPressure()
			if time.Since(lastSweep) >= snapshotSweepInterval {
				s.sweepSnapshots(context.Background())
				lastSweep = time.Now()
			}
		}
	}()
}

// liveRuns returns the runs of interactive sessions in this process.
func (s *Service) liveRuns() []*interactiveRun {
	s.runningMu.Lock()
	defer s.runningMu.Unlock()
	var out []*interactiveRun
	for _, job := range s.running {
		if job.run != nil {
			out = append(out, job.run)
		}
	}
	return out
}

// waitsIdle reports whether the run has a VM and waits for input with nothing
// to do, and since when. The caller holds r.mu.
func (r *interactiveRun) waitsIdleLocked() (time.Time, bool) {
	if !r.started || r.suspended || r.sandbox == nil || r.busy != activityIdle ||
		len(r.queue) > 0 || r.suspendPending || r.ctx.Err() != nil {
		return time.Time{}, false
	}
	return r.idleSince, true
}

// noteAttention moves the idle clock of the run on to at, because a person
// looked at the chat's preview then. The idle suspend and capacity pressure
// both measure from the idle clock, so a chat whose preview is in use is the
// last one either suspends. The clock only moves forward, and it is read
// again when the suspend runs, so a look that comes after the policy asked
// for a suspend still keeps the chat.
func (r *interactiveRun) noteAttention(at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at.After(r.idleSince) {
		r.idleSince = at
	}
}

// suspendMinIdle is how long a run must have been idle for a suspend with
// reason to go ahead, or zero when a suspend for reason does not depend on
// the idle clock.
func (s *Service) suspendMinIdle(reason string) time.Duration {
	switch reason {
	case suspendReasonIdle:
		return s.interactive.IdleSuspend
	case suspendReasonPressure:
		return pressureMinIdle
	default:
		return 0
	}
}

// requestSuspend puts a suspend in the mailbox and returns where the loop
// signals that it handled it, or nil when the mailbox is closed.
func (r *interactiveRun) requestSuspend(reason string) chan struct{} {
	done := make(chan struct{})
	r.mu.Lock()
	r.suspendPending = true
	r.mu.Unlock()
	if err := r.push(runCommand{kind: commandSuspend, reason: reason, done: done}); err != nil {
		r.mu.Lock()
		r.suspendPending = false
		r.mu.Unlock()
		return nil
	}
	return done
}

// applyIdlePolicy suspends the sessions that have waited for input longer than
// the idle timeout, and cycles the VM of a session whose proxy CA nears its
// end.
func (s *Service) applyIdlePolicy(now time.Time) {
	for _, r := range s.liveRuns() {
		r.mu.Lock()
		since, idle := r.waitsIdleLocked()
		caNotAfter := r.caNotAfter
		// A cycle that did not give the VM a later CA is not tried again
		// for the same CA, so a provider that keeps the CA does not make
		// the session cycle on every tick.
		rotate := !caNotAfter.IsZero() && caNotAfter.Sub(now) < caRotateMargin && !caNotAfter.Equal(r.caCycledFor)
		r.mu.Unlock()
		if !idle {
			continue
		}
		switch {
		case s.interactive.IdleSuspend > 0 && now.Sub(since) >= s.interactive.IdleSuspend:
			r.requestSuspend(suspendReasonIdle)
		case rotate:
			r.log.Info("the VM's proxy CA nears its end; suspending and resuming the session", "not_after", caNotAfter)
			r.mu.Lock()
			r.caCycledFor = caNotAfter
			r.mu.Unlock()
			if r.requestSuspend(suspendReasonCertificate) != nil {
				_ = r.push(runCommand{kind: commandResume, reason: suspendReasonCertificate})
			}
		}
	}
}

// notePressure records that a request for need waits for capacity. The
// session that has waited for input longest is suspended to make room.
// excludeID is the session that waits, which is never the one suspended.
func (s *Service) notePressure(need scheduler.Request, excludeID string) {
	s.pressure.mu.Lock()
	s.pressure.need = need
	s.pressure.waiting = true
	s.pressure.mu.Unlock()
	go s.relievePressure(excludeID)
}

// checkPressure suspends one more session while a request still waits for
// capacity that is not free. The scheduler tells a waiter only when its place
// in the queue changes, so a waiter that stays first after one suspend is
// served from here.
func (s *Service) checkPressure() {
	s.pressure.mu.Lock()
	need, waiting := s.pressure.need, s.pressure.waiting
	s.pressure.mu.Unlock()
	if !waiting {
		return
	}
	_, free, queued := s.scheduler.Snapshot()
	if queued == 0 || free.Fits(need) {
		// Nothing waits, or what waits is held back by something other than
		// capacity, such as a tenant limit, which a suspend does not help.
		s.pressure.mu.Lock()
		s.pressure.waiting = false
		s.pressure.mu.Unlock()
		return
	}
	s.relievePressure("")
}

// relievePressure suspends the live session that has waited for input the
// longest, one at a time.
func (s *Service) relievePressure(excludeID string) {
	s.pressure.mu.Lock()
	if s.pressure.inFlight {
		s.pressure.mu.Unlock()
		return
	}
	s.pressure.inFlight = true
	s.pressure.mu.Unlock()
	release := func() {
		s.pressure.mu.Lock()
		s.pressure.inFlight = false
		s.pressure.mu.Unlock()
	}

	var victim *interactiveRun
	var oldest time.Time
	now := time.Now()
	for _, r := range s.liveRuns() {
		if r.id == excludeID {
			continue
		}
		r.mu.Lock()
		since, idle := r.waitsIdleLocked()
		r.mu.Unlock()
		if !idle || now.Sub(since) < pressureMinIdle {
			continue
		}
		if victim == nil || since.Before(oldest) {
			victim, oldest = r, since
		}
	}
	if victim == nil {
		release()
		return
	}
	victim.log.Info("suspending an idle session to free capacity", "idle", now.Sub(oldest))
	done := victim.requestSuspend(suspendReasonPressure)
	if done == nil {
		release()
		return
	}
	go func() {
		defer release()
		select {
		case <-done:
		case <-s.shutdownCtx.Done():
		}
	}()
}

// suspendForShutdown suspends the live interactive sessions before the
// process stops, so each resumes from a memory snapshot in the next one. A
// running turn is interrupted first and gets shutdownTurnGrace to end. It
// suspends a few sessions at a time and gives up when ctx ends; a session it
// does not reach gets a final checkpoint when its run stops.
func (s *Service) suspendForShutdown(ctx context.Context) {
	runs := s.liveRuns()
	if len(runs) == 0 {
		return
	}
	for _, r := range runs {
		r.interrupt()
	}
	graceEnd := time.Now().Add(shutdownTurnGrace)
	var idle []*interactiveRun
	for len(runs) > 0 {
		var busy []*interactiveRun
		for _, r := range runs {
			r.mu.Lock()
			_, ok := r.waitsIdleLocked()
			suspended := r.suspended || r.ctx.Err() != nil
			r.mu.Unlock()
			switch {
			case suspended:
			case ok:
				idle = append(idle, r)
			default:
				busy = append(busy, r)
			}
		}
		runs = busy
		if len(runs) == 0 || time.Now().After(graceEnd) || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
	if len(idle) == 0 {
		return
	}

	slog.Info("suspending interactive sessions before shutdown", "count", len(idle))
	slots := make(chan struct{}, shutdownSuspendParallel)
	var wg sync.WaitGroup
	for _, r := range idle {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		done := r.requestSuspend(suspendReasonShutdown)
		if done == nil {
			<-slots
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			select {
			case <-done:
			case <-ctx.Done():
			}
		}()
	}
	wg.Wait()
}

// shutdownSuspendBudget is how much of a shutdown's time suspending sessions
// may take, leaving the rest for the runs to stop.
func shutdownSuspendBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)*2/3)
	}
	return context.WithTimeout(ctx, budget)
}

// sweepSnapshots enforces the snapshot limits: a snapshot of a session that
// has ended or no longer exists is deleted, then those older than the
// retention, then the oldest until the total is under the cap. A session
// whose snapshot is deleted resumes from its checkpoint.
func (s *Service) sweepSnapshots(ctx context.Context) {
	root := s.interactive.SnapshotDir
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type snap struct {
		id, dir string
		at      time.Time
		size    int64
	}
	var snaps []snap
	var total int64
	now := time.Now()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		id, dir := e.Name(), filepath.Join(root, e.Name())
		sess, err := s.sessionMgr.Get(ctx, id)
		if err != nil || sess.State.IsTerminal() {
			s.dropSnapshot(ctx, id, dir, "its session has ended")
			continue
		}
		if sess.State == session.StateSuspending {
			// Being written now.
			continue
		}
		at := snapshotTime(dir)
		if s.interactive.SnapshotRetention > 0 && now.Sub(at) > s.interactive.SnapshotRetention {
			s.dropSnapshot(ctx, id, dir, "it is older than the retention")
			continue
		}
		size := dirSize(dir)
		total += size
		snaps = append(snaps, snap{id: id, dir: dir, at: at, size: size})
	}
	if s.interactive.MaxSnapshotBytes <= 0 || total <= s.interactive.MaxSnapshotBytes {
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].at.Before(snaps[j].at) })
	for _, sn := range snaps {
		if total <= s.interactive.MaxSnapshotBytes {
			return
		}
		s.dropSnapshot(ctx, sn.id, sn.dir, "the snapshots use more disk than the cap")
		total -= sn.size
	}
}

// dropSnapshot deletes a session's snapshot and clears it from the session's
// record. A resume that reads the snapshot at the same time fails and boots
// from the checkpoint instead, so no lock with the run is needed.
func (s *Service) dropSnapshot(ctx context.Context, sessionID, dir, why string) {
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("could not delete a snapshot", "session_id", sessionID, "error", err)
		return
	}
	slog.Info("deleted a session snapshot", "session_id", sessionID, "reason", why)
	info, err := s.sessionMgr.GetSuspendInfo(ctx, sessionID)
	if err != nil || info.SnapshotDir != dir {
		return
	}
	info.SnapshotDir = ""
	if err := s.sessionMgr.SaveSuspendInfo(ctx, info); err != nil {
		slog.Warn("could not clear the snapshot from the session record", "session_id", sessionID, "error", err)
	}
}

// snapshotTime is when a snapshot was made: from its record, or the
// directory's modification time when there is no record.
func snapshotTime(dir string) time.Time {
	if rec, err := readSnapshotRecord(dir); err == nil && !rec.SuspendedAt.IsZero() {
		return rec.SuspendedAt
	}
	if fi, err := os.Stat(dir); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// dirSize is the disk space the files under dir take. It counts allocated
// blocks, not lengths: a snapshot's disk file is sparse, and its length is the
// size of the whole virtual disk. Blocks a file shares with the base image
// through a copy-on-write clone are counted too, so the figure is an upper
// bound.
func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			total += st.Blocks * 512
		} else {
			total += fi.Size()
		}
		return nil
	})
	return total
}
