package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/session"
)

// followEvent is one item from a follower: an event of the session, a notice
// about the connection, or the end of the stream.
type followEvent struct {
	update *v1.SessionUpdate
	notice string
	// done is set on the last item. err is nil when the session finished.
	done bool
	err  error
}

// follower watches one session and connects again when the stream drops. An
// interactive session can stay open for days, and a connection that lives that
// long through proxies and laptop sleeps will break. Each new stream starts
// after the last durable event already received, so nothing prints twice and
// nothing is lost.
type follower struct {
	oc        kvarnv1connect.OrchestratorServiceClient
	sessionID string
	// backoff is the wait before attempt n (1-based) to connect again.
	backoff func(attempt int) time.Duration
}

// run sends the session's events to out until the session finishes, a
// permanent error occurs, or ctx is cancelled. It closes out when it returns.
func (f *follower) run(ctx context.Context, from int64, out chan<- followEvent) {
	defer close(out)
	send := func(ev followEvent) bool {
		select {
		case out <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}

	last := from
	attempt := 0
	for {
		err := f.stream(ctx, last, func(u *v1.SessionUpdate) bool {
			attempt = 0
			// Live-only events carry sequence 0 and cannot be resumed from.
			if u.Sequence > last {
				last = u.Sequence
			}
			return send(followEvent{update: u})
		})
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, io.EOF):
			// The server ends the stream when the session finishes. A stream
			// can also end because the server stopped, so the state decides.
			if f.finished(ctx) {
				send(followEvent{done: true})
				return
			}
			err = errors.New("the stream ended before the session finished")
		case permanent(err):
			send(followEvent{done: true, err: fmt.Errorf("watch session: %w", err)})
			return
		}
		attempt++
		if !send(followEvent{notice: fmt.Sprintf("[watch] connection lost (%v), connecting again after event %d", err, last)}) {
			return
		}
		select {
		case <-time.After(f.backoff(attempt)):
		case <-ctx.Done():
			return
		}
	}
}

// stream opens one WatchSession stream and hands each event to fn until the
// stream fails or fn returns false. It returns io.EOF when the server ends the
// stream.
func (f *follower) stream(ctx context.Context, from int64, fn func(*v1.SessionUpdate) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := f.oc.WatchSession(ctx, &v1.WatchSessionRequest{
		SessionId:    f.sessionID,
		FromSequence: from,
	})
	if err != nil {
		return err
	}
	defer stream.Close()
	for {
		msg, err := stream.Receive()
		if err != nil {
			return err
		}
		if !fn(msg) {
			return ctx.Err()
		}
	}
}

// finished reports whether the session is in a terminal state. An error reads
// as not finished, so the follower tries again rather than stopping early.
func (f *follower) finished(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	sess, err := f.oc.GetSession(ctx, &v1.GetSessionRequest{SessionId: f.sessionID})
	if err != nil {
		return false
	}
	return session.State(sess.State).IsTerminal()
}

// permanent reports whether an error will come back the same on every attempt,
// so connecting again only hides it.
func permanent(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodePermissionDenied, connect.CodeUnauthenticated,
		connect.CodeInvalidArgument, connect.CodeUnimplemented, connect.CodeFailedPrecondition:
		return true
	}
	return false
}

// defaultBackoff doubles the wait from 250 ms up to 5 s.
func defaultBackoff(attempt int) time.Duration {
	d := 250 * time.Millisecond
	for i := 1; i < attempt && d < 5*time.Second; i++ {
		d *= 2
	}
	return min(d, 5*time.Second)
}
