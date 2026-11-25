package session

import (
	"encoding/json"
	"time"

	"github.com/aholstenson/kvarn/internal/boottime"
)

const kindBootTiming = "boot_timing"

// BootTimingEvent records how long a sandbox took to become ready for the
// agent, phase by phase. It is durable, so the timing of a boot stays
// readable after the run, which is when an operator compares boots.
type BootTimingEvent struct {
	SessionID string
	Kind      boottime.Kind
	// Total is from when the job entered the backlog, or the resume started,
	// until the sandbox was ready.
	Total time.Duration
	// Phases are in the order they started.
	Phases []boottime.Phase
}

func (BootTimingEvent) isSessionEvent() {}

type bootPhasePayload struct {
	Name       string `json:"name"`
	DurationMs int64  `json:"duration_ms"`
}

type bootTimingPayload struct {
	SessionID string             `json:"session_id"`
	Kind      string             `json:"kind"`
	TotalMs   int64              `json:"total_ms"`
	Phases    []bootPhasePayload `json:"phases,omitempty"`
}

func encodeBootTiming(ev BootTimingEvent) ([]byte, error) {
	p := bootTimingPayload{
		SessionID: ev.SessionID,
		Kind:      string(ev.Kind),
		TotalMs:   ev.Total.Milliseconds(),
	}
	for _, ph := range ev.Phases {
		p.Phases = append(p.Phases, bootPhasePayload{Name: ph.Name, DurationMs: ph.Duration.Milliseconds()})
	}
	return json.Marshal(p)
}

func decodeBootTiming(payload []byte) (Event, error) {
	var p bootTimingPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, err
	}
	ev := BootTimingEvent{
		SessionID: p.SessionID,
		Kind:      boottime.Kind(p.Kind),
		Total:     time.Duration(p.TotalMs) * time.Millisecond,
	}
	for _, ph := range p.Phases {
		ev.Phases = append(ev.Phases, boottime.Phase{Name: ph.Name, Duration: time.Duration(ph.DurationMs) * time.Millisecond})
	}
	return ev, nil
}
