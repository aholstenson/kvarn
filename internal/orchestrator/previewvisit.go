package orchestrator

import (
	"context"
	"sync"
	"time"

	"github.com/aholstenson/kvarn/internal/preview"
	"github.com/aholstenson/kvarn/internal/session"
)

// A visit to the preview of a suspended chat resumes the chat. This is the
// second path where an unauthenticated request starts something, so it has
// the guards of auto-start (previewauto.go): one resume per chat at a time, a
// rate limit over all chats, and a chat whose resume failed is not tried again
// on every page load. Only a request that a person made resumes a chat; the
// requests a page makes by itself, monitors and crawlers do not. The resume
// is the one that ResumeSession asks for, at the same priority.

// resumeReasonPreview is the reason recorded on a resume that a visit to the
// chat's preview asked for.
const resumeReasonPreview = "preview"

// chatVisitResumeWindow and chatVisitResumeBurst bound how many chats visits
// may resume in one window. A resume holds a VM for as long as the chat stays
// idle, so the limit is below the one for auto-start, which is mostly a
// lookup.
const (
	chatVisitResumeWindow = time.Minute
	chatVisitResumeBurst  = 10
)

// chatVisitRetryDelay is how long after a failed resume a visit does not try
// again. A resume that failed because the chat's work cannot be booted fails
// the same way the next time, and a page load must not cost a VM boot each
// time.
const chatVisitRetryDelay = previewBootRetryDelay

// chatVisit is what a visit to the preview of a chat that does not serve now
// found.
type chatVisit int

const (
	// visitHold means nothing is asked of the chat: it is live or resumes
	// already, or the request is not one a person made.
	visitHold chatVisit = iota
	// visitResuming means the visit asked the chat to resume, or a resume a
	// visit asked for is in progress.
	visitResuming
	// visitGone means the chat has ended or does not exist.
	visitGone
	// visitFailed means a resume a visit asked for failed a short time ago.
	visitFailed
	// visitRefused means the chat cannot be resumed now: the host drains, or
	// the rate limit is used up.
	visitRefused
)

// chatVisitResumer holds the single-flight, the record of failed resumes and
// the rate limit of resumes that visits ask for.
type chatVisitResumer struct {
	now func() time.Time

	mu       sync.Mutex
	inflight map[string]bool
	failed   map[string]time.Time
	limit    windowLimiter
}

func newChatVisitResumer(now func() time.Time) *chatVisitResumer {
	return &chatVisitResumer{
		now:      now,
		inflight: make(map[string]bool),
		failed:   make(map[string]time.Time),
		limit:    windowLimiter{window: chatVisitResumeWindow, burst: chatVisitResumeBurst},
	}
}

// failedRecently reports whether a resume a visit asked for failed less than
// chatVisitRetryDelay ago.
func (v *chatVisitResumer) failedRecently(sessionID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	at, ok := v.failed[sessionID]
	if !ok {
		return false
	}
	if v.now().Sub(at) >= chatVisitRetryDelay {
		delete(v.failed, sessionID)
		return false
	}
	return true
}

// resuming reports whether a resume a visit asked for is in progress.
func (v *chatVisitResumer) resuming(sessionID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.inflight[sessionID]
}

// begin claims the resume of a chat. It returns visitResuming when another
// visit holds it, visitRefused when the rate limit is used up, and visitHold
// when the caller now holds it and must call finish.
func (v *chatVisitResumer) begin(sessionID string) chatVisit {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.inflight[sessionID] {
		return visitResuming
	}
	if !v.limit.allow(v.now()) {
		return visitRefused
	}
	v.inflight[sessionID] = true
	return visitHold
}

// finish gives the claim of begin back and records whether the resume
// failed.
func (v *chatVisitResumer) finish(sessionID string, failed bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.inflight, sessionID)
	if failed {
		if len(v.failed) >= previewDenialCacheMax {
			v.failed = make(map[string]time.Time, previewDenialCacheMax)
		}
		v.failed[sessionID] = v.now()
	} else {
		delete(v.failed, sessionID)
	}
}

// noteChatAttention moves the idle clock of a live chat on, because a person
// looked at its preview.
func (s *Service) noteChatAttention(sessionID string) {
	if run := s.interactiveRunFor(sessionID); run != nil {
		run.noteAttention(time.Now())
	}
}

// visitChat handles a request for the preview of a chat that does not serve
// now. A request a person made resumes a suspended chat. It returns what it
// found, with the session when there is one.
func (s *Service) visitChat(ctx context.Context, sessionID string, act preview.Activity) (chatVisit, *session.Session) {
	if s.sessionMgr == nil {
		return visitGone, nil
	}
	sess, err := s.sessionMgr.Get(ctx, sessionID)
	switch {
	case err != nil:
		// The store has no sentinel for a missing session. A chat preview
		// record outlives its session only when the record was not removed
		// with the chat's work, and then nothing can serve it.
		return visitGone, nil
	case !sess.Interactive || sess.State.IsTerminal():
		return visitGone, sess
	case sess.State != session.StateSuspended:
		return visitHold, sess
	case s.visits.failedRecently(sessionID):
		return visitFailed, sess
	case act != preview.ActivityAttention:
		return visitHold, sess
	case s.isDraining():
		return visitRefused, sess
	}
	if got := s.visits.begin(sessionID); got != visitHold {
		return got, sess
	}

	// The run outlives the request, so it is not built on the request's
	// context.
	run, err := s.liveRun(context.WithoutCancel(ctx), sess)
	if err != nil {
		s.visits.finish(sessionID, true)
		return visitFailed, sess
	}
	done := make(chan struct{})
	if err := run.push(runCommand{kind: commandResume, reason: resumeReasonPreview, done: done}); err != nil {
		s.visits.finish(sessionID, true)
		return visitFailed, sess
	}
	go func() {
		select {
		case <-done:
		case <-run.ctx.Done():
			s.visits.finish(sessionID, false)
			return
		}
		run.mu.Lock()
		failed := run.suspended
		run.mu.Unlock()
		s.visits.finish(sessionID, failed && run.ctx.Err() == nil)
	}()
	return visitResuming, sess
}
