package chat

import (
	"context"
	"crypto/rand"
	"time"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
)

// rpcTimeout bounds one call to the orchestrator, so a stalled call cannot
// hold the chat view for longer than a person waits.
const rpcTimeout = 30 * time.Second

// sendAttempts is how many times a message is sent before the error is shown.
const sendAttempts = 4

// newIdempotencyKey returns a fresh key for one message. The orchestrator
// records a message with a given key once, so the retries of one send can
// never post the same message twice.
func newIdempotencyKey() string {
	return "cli-" + rand.Text()
}

// sendMessage sends req and tries again on errors that can go away, with the
// same idempotency key on every attempt. An attempt that reached the server
// before its reply was lost then comes back as a duplicate instead of a second
// message.
func sendMessage(ctx context.Context, oc kvarnv1connect.OrchestratorServiceClient, req *v1.SendMessageRequest, backoff func(int) time.Duration) (*v1.SendMessageResponse, error) {
	var lastErr error
	for attempt := 1; attempt <= sendAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-time.After(backoff(attempt - 1)):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
		resp, err := oc.SendMessage(callCtx, req)
		cancel()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryable(err) || ctx.Err() != nil {
			break
		}
	}
	return nil, lastErr
}

// retryable reports whether an error says the request may not have arrived,
// so sending it again can succeed.
func retryable(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeAborted:
		return true
	}
	return false
}
