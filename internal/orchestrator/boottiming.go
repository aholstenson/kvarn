package orchestrator

import (
	"context"
	"log/slog"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/boottime"
	"github.com/aholstenson/kvarn/internal/session"
)

// newStartTimeline starts the timeline of a run's first boot. The boot starts
// when the job entered the backlog, so the wait there is its first phase.
func (s *Service) newStartTimeline(ctx context.Context, sessionID string) *boottime.Timeline {
	timing := boottime.New()
	if sess, err := s.sessionMgr.Get(ctx, sessionID); err == nil {
		queued := sess.QueuedAt
		if queued.IsZero() {
			queued = sess.CreatedAt
		}
		timing.MeasureSince(boottime.Backlog, queued)
	}
	return timing
}

// reportBoot reports a boot that succeeded in three places: the boot phase
// histogram, for trends per project; one log line, for one boot an operator
// looks into; and a durable session event, for whoever follows the session.
// A boot that failed is not reported, because its phases stop at the failure
// and would make the phases look faster than they are.
func (s *Service) reportBoot(ctx context.Context, sessionID, project string, kind boottime.Kind, timing *boottime.Timeline, log *slog.Logger) {
	if timing == nil {
		return
	}
	total, phases := timing.Total(), timing.Phases()
	for _, p := range phases {
		s.instruments.RecordBootPhase(ctx, project, string(kind), p.Name, p.Duration.Seconds())
	}
	s.instruments.RecordBootPhase(ctx, project, string(kind), boottime.TotalPhase, total.Seconds())

	attrs := append([]slog.Attr{slog.String("kind", string(kind))}, boottime.LogAttrs(total, phases)...)
	log.LogAttrs(ctx, slog.LevelInfo, "sandbox ready", attrs...)

	s.sessionMgr.EmitEvent(ctx, sessionID, session.BootTimingEvent{
		SessionID: sessionID,
		Kind:      kind,
		Total:     total,
		Phases:    phases,
	})
}

// bootTimingToUpdate converts a BootTimingEvent into its wire form.
func bootTimingToUpdate(e session.BootTimingEvent) *v1.SessionUpdate {
	bt := &v1.BootTiming{
		Kind:    bootKindToProto(e.Kind),
		TotalMs: e.Total.Milliseconds(),
	}
	for _, p := range e.Phases {
		bt.Phases = append(bt.Phases, &v1.BootPhase{Name: p.Name, DurationMs: p.Duration.Milliseconds()})
	}
	return &v1.SessionUpdate{
		SessionId: e.SessionID,
		Event:     &v1.SessionUpdate_BootTiming{BootTiming: bt},
	}
}

func bootKindToProto(k boottime.Kind) v1.BootKind {
	switch k {
	case boottime.KindStart:
		return v1.BootKind_BOOT_KIND_START
	case boottime.KindSnapshotResume:
		return v1.BootKind_BOOT_KIND_SNAPSHOT_RESUME
	case boottime.KindColdResume:
		return v1.BootKind_BOOT_KIND_COLD_RESUME
	default:
		return v1.BootKind_BOOT_KIND_UNSPECIFIED
	}
}
