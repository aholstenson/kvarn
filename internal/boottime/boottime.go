// Package boottime measures how long each phase of a sandbox boot takes.
//
// A boot is everything between "the job is accepted" and "the agent can
// start": the wait in the backlog, the clone, the wait for capacity, the VM,
// the runner, the dependency install and the setup steps. The orchestrator
// reports the phases as a metric, a log line and a session event, so an
// operator can see which phase to make faster for which project.
//
// A Timeline is safe for concurrent use, and every method accepts a nil
// Timeline and does nothing, so code that boots a sandbox without a caller
// that wants the timing needs no checks.
package boottime

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Phase names. They are metric label values, so they must stay stable. A
// phase that a boot does not go through is not recorded.
const (
	// Backlog is the time from when the job entered the backlog until its run
	// started to prepare.
	Backlog = "backlog"
	// Staging is the wait for a clone permit.
	Staging = "staging"
	// Clone is the clone of the repository on the host.
	Clone = "clone"
	// Config is reading kvarn.yml, settling the mode, planning the prompt
	// attachments and resolving the pull request behavior.
	Config = "config"
	// MergeBase is the fetch of the branches of the run's git endpoint into
	// the clone, which includes the base branch and the history down to its
	// merge base with the work.
	MergeBase = "merge_base"
	// Admission is the wait in the scheduler for capacity.
	Admission = "admission"
	// VMCreate is the provider's VM create, every attempt added together.
	VMCreate = "vm_create"
	// RunnerConnect is the wait for the runner in the guest to register.
	RunnerConnect = "runner_connect"
	// GuestConfig is the proxy CA install, the host aliases and the git
	// identity: the guest configuration that comes before the first network
	// access.
	GuestConfig = "guest_config"
	// Transfer is the upload of the repository and the checkout in the guest.
	Transfer = "transfer"
	// CacheRestore is the restore of the project's tool caches.
	CacheRestore = "cache_restore"
	// Dependencies is the install of the kvarn.yml dependencies.
	Dependencies = "dependencies"
	// Tools is the profile scripts, the shell session and the provisioning
	// of registered tools.
	Tools = "tools"
	// Setup is the kvarn.yml setup steps and health checks.
	Setup = "setup"
	// SnapshotRestore is the provider's restore of a VM from a memory
	// snapshot.
	SnapshotRestore = "snapshot_restore"
)

// TotalPhase is the phase label the whole boot is reported under, next to
// the phases themselves.
const TotalPhase = "total"

// Kind is what kind of boot a Timeline measures. It is a metric label value.
type Kind string

const (
	// KindStart is the first boot of a run.
	KindStart Kind = "start"
	// KindSnapshotResume is the resume of an interactive session from a
	// memory snapshot.
	KindSnapshotResume Kind = "snapshot_resume"
	// KindColdResume is the resume of an interactive session on a new VM
	// that boots from the checkpoint commit.
	KindColdResume Kind = "cold_resume"
)

// Phase is the time one phase of a boot took.
type Phase struct {
	Name     string
	Duration time.Duration
}

// Timeline records the phases of one boot.
type Timeline struct {
	mu     sync.Mutex
	now    func() time.Time
	start  time.Time
	phases []Phase
}

// New starts a Timeline now.
func New() *Timeline { return NewWithClock(time.Now) }

// NewWithClock starts a Timeline that reads the time from now.
func NewWithClock(now func() time.Time) *Timeline {
	return &Timeline{now: now, start: now()}
}

// Measure starts the named phase and returns the function that ends it. A
// phase that is measured again, such as the VM create of a boot that is
// tried again, adds to the time it has. The returned function does nothing
// after its first call, so a caller can defer it and also call it early.
func (t *Timeline) Measure(name string) (stop func()) {
	if t == nil {
		return func() {}
	}
	began := t.now()
	var once sync.Once
	return func() {
		once.Do(func() { t.add(name, t.now().Sub(began)) })
	}
}

// MeasureSince records the named phase from since until now. A phase that
// began before the Timeline moves the start of the Timeline back to since,
// so the total includes it.
func (t *Timeline) MeasureSince(name string, since time.Time) {
	if t == nil || since.IsZero() {
		return
	}
	now := t.now()
	if since.After(now) {
		return
	}
	t.mu.Lock()
	if since.Before(t.start) {
		t.start = since
	}
	t.mu.Unlock()
	t.add(name, now.Sub(since))
}

func (t *Timeline) add(name string, d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.phases {
		if t.phases[i].Name == name {
			t.phases[i].Duration += d
			return
		}
	}
	t.phases = append(t.phases, Phase{Name: name, Duration: d})
}

// Phases returns the recorded phases in the order they first started.
func (t *Timeline) Phases() []Phase {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]Phase, len(t.phases))
	copy(out, t.phases)
	return out
}

// Total returns the time from the start of the Timeline until now. It is
// more than the sum of the phases, because the small steps between them are
// not phases of their own.
func (t *Timeline) Total() time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	start := t.start
	t.mu.Unlock()
	return t.now().Sub(start)
}

// LogAttrs returns one attribute for each phase and one for the total, with
// the durations in milliseconds, so a log query can sum and compare them.
func LogAttrs(total time.Duration, phases []Phase) []slog.Attr {
	attrs := make([]slog.Attr, 0, len(phases)+1)
	attrs = append(attrs, slog.Int64("total_ms", total.Milliseconds()))
	for _, p := range phases {
		attrs = append(attrs, slog.Int64(p.Name+"_ms", p.Duration.Milliseconds()))
	}
	return attrs
}

// minSummaryPhase is the shortest phase a summary names. Shorter phases only
// make the line longer without changing where the time went.
const minSummaryPhase = 100 * time.Millisecond

// Summary returns one line for a person, such as
// "booted in 41s (vm_create 9.2s, dependencies 25s)".
func Summary(kind Kind, total time.Duration, phases []Phase) string {
	var b strings.Builder
	switch kind {
	case KindSnapshotResume:
		b.WriteString("resumed from snapshot in ")
	case KindColdResume:
		b.WriteString("resumed on a new VM in ")
	default:
		b.WriteString("booted in ")
	}
	b.WriteString(FormatDuration(total))
	var parts []string
	for _, p := range phases {
		if p.Duration < minSummaryPhase {
			continue
		}
		parts = append(parts, p.Name+" "+FormatDuration(p.Duration))
	}
	if len(parts) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
	}
	return b.String()
}

// FormatDuration rounds d to the precision a person reads a boot phase at:
// tenths of a second under ten seconds, whole seconds under a minute, and
// minutes with seconds above that.
func FormatDuration(d time.Duration) string {
	switch {
	case d < 10*time.Second:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Round(time.Second).Seconds()))
	default:
		d = d.Round(time.Second)
		return fmt.Sprintf("%dm%02ds", int(d/time.Minute), int((d%time.Minute)/time.Second))
	}
}
