package session

import (
	"encoding/json"
	"time"
)

const kindSubmitResult = "submit_result"

// SubmitOutcome is how a submit of an interactive session ended, or that its
// delivery waits to try again.
type SubmitOutcome string

const (
	// SubmitDelivered is a delivery that landed on the forge.
	SubmitDelivered SubmitOutcome = "delivered"
	// SubmitNothingNew is a submit with no change since the last one.
	SubmitNothingNew SubmitOutcome = "nothing_new"
	// SubmitNothingDelivered is a submit whose mode delivers nowhere, or
	// whose project has no forge.
	SubmitNothingDelivered SubmitOutcome = "nothing_delivered"
	// SubmitRetryScheduled is a delivery that waits for its next attempt. It
	// is the only outcome that is not final.
	SubmitRetryScheduled SubmitOutcome = "retry_scheduled"
	// SubmitStopped is a submit that the validation stopped.
	SubmitStopped SubmitOutcome = "stopped"
	// SubmitFailed is a submit that failed before the delivery started.
	SubmitFailed SubmitOutcome = "failed"
	// SubmitDeliveryFailed is a delivery that failed for good.
	SubmitDeliveryFailed SubmitOutcome = "delivery_failed"
	// SubmitCancelled is a delivery that was cancelled.
	SubmitCancelled SubmitOutcome = "cancelled"
	// SubmitInterrupted is a submit that the end of the session or of the
	// process stopped before the delivery had the work.
	SubmitInterrupted SubmitOutcome = "interrupted"
)

// Final reports whether the outcome ends the submit. Each submit gets
// exactly one final outcome.
func (o SubmitOutcome) Final() bool {
	return o != SubmitRetryScheduled
}

// SubmitResultEvent reports the outcome of a submit of an interactive
// session. It is durable, so a client that connects again finds it.
type SubmitResultEvent struct {
	SessionID string
	// SubmitID is the ID SubmitSession returned. Empty when the submit is
	// not known, such as for a stored delivery that could not be read.
	SubmitID string
	Outcome  SubmitOutcome
	// Message is the text the session shows for the outcome.
	Message string
	// PullRequestURL is the pull request the submit delivered to, and
	// PullRequestCreated is set when this submit opened it.
	PullRequestURL     string
	PullRequestCreated bool
	// Branch and Commit are what the delivery pushed, once the push landed.
	Branch string
	Commit string
	// Attempts, NextAttemptAt and Deadline describe a delivery that waits:
	// the attempts made so far, when the next one starts and when the
	// delivery gives up.
	Attempts      int
	NextAttemptAt time.Time
	Deadline      time.Time
}

func (SubmitResultEvent) isSessionEvent() {}

type submitResultPayload struct {
	SessionID          string `json:"session_id"`
	SubmitID           string `json:"submit_id,omitempty"`
	Outcome            string `json:"outcome"`
	Message            string `json:"message,omitempty"`
	PullRequestURL     string `json:"pull_request_url,omitempty"`
	PullRequestCreated bool   `json:"pull_request_created,omitempty"`
	Branch             string `json:"branch,omitempty"`
	Commit             string `json:"commit,omitempty"`
	Attempts           int    `json:"attempts,omitempty"`
	// The times are unix microseconds, as everywhere else in the store; 0
	// means not set.
	NextAttemptAt int64 `json:"next_attempt_at,omitempty"`
	Deadline      int64 `json:"deadline,omitempty"`
}

func encodeSubmitResult(ev SubmitResultEvent) ([]byte, error) {
	p := &submitResultPayload{
		SessionID:          ev.SessionID,
		SubmitID:           ev.SubmitID,
		Outcome:            string(ev.Outcome),
		Message:            ev.Message,
		PullRequestURL:     ev.PullRequestURL,
		PullRequestCreated: ev.PullRequestCreated,
		Branch:             ev.Branch,
		Commit:             ev.Commit,
		Attempts:           ev.Attempts,
		NextAttemptAt:      optionalMicros(ev.NextAttemptAt),
		Deadline:           optionalMicros(ev.Deadline),
	}
	// The message can quote a long error from the forge.
	return marshalCapped(p, func(remaining int) {
		p.Message = trimField(p.Message, remaining)
	})
}

func decodeSubmitResult(payload []byte) (Event, error) {
	var p submitResultPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, err
	}
	return SubmitResultEvent{
		SessionID:          p.SessionID,
		SubmitID:           p.SubmitID,
		Outcome:            SubmitOutcome(p.Outcome),
		Message:            p.Message,
		PullRequestURL:     p.PullRequestURL,
		PullRequestCreated: p.PullRequestCreated,
		Branch:             p.Branch,
		Commit:             p.Commit,
		Attempts:           p.Attempts,
		NextAttemptAt:      fromOptionalMicros(p.NextAttemptAt),
		Deadline:           fromOptionalMicros(p.Deadline),
	}, nil
}

func optionalMicros(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ToMicros(t)
}

func fromOptionalMicros(us int64) time.Time {
	if us == 0 {
		return time.Time{}
	}
	return FromMicros(us)
}
