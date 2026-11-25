package boottime_test

import (
	"log/slog"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/boottime"
)

// fakeClock is a clock that moves only when a test moves it.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

var _ = Describe("Timeline", func() {
	var (
		clock *fakeClock
		tl    *boottime.Timeline
	)

	BeforeEach(func() {
		clock = &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
		tl = boottime.NewWithClock(clock.now)
	})

	It("records each phase in the order it started", func() {
		stop := tl.Measure(boottime.Clone)
		clock.advance(2 * time.Second)
		stop()
		stop = tl.Measure(boottime.VMCreate)
		clock.advance(9 * time.Second)
		stop()

		Expect(tl.Phases()).To(Equal([]boottime.Phase{
			{Name: boottime.Clone, Duration: 2 * time.Second},
			{Name: boottime.VMCreate, Duration: 9 * time.Second},
		}))
		Expect(tl.Total()).To(Equal(11 * time.Second))
	})

	It("adds a phase that is measured again to the time it has", func() {
		for range 2 {
			stop := tl.Measure(boottime.VMCreate)
			clock.advance(3 * time.Second)
			stop()
			clock.advance(time.Second)
		}

		Expect(tl.Phases()).To(Equal([]boottime.Phase{
			{Name: boottime.VMCreate, Duration: 6 * time.Second},
		}))
		Expect(tl.Total()).To(Equal(8 * time.Second))
	})

	It("counts a phase once when its stop function is called twice", func() {
		stop := tl.Measure(boottime.Setup)
		clock.advance(time.Second)
		stop()
		clock.advance(time.Second)
		stop()

		Expect(tl.Phases()).To(Equal([]boottime.Phase{{Name: boottime.Setup, Duration: time.Second}}))
	})

	It("moves the start back for a phase that began before the timeline", func() {
		queued := clock.now().Add(-30 * time.Second)
		tl.MeasureSince(boottime.Backlog, queued)
		clock.advance(5 * time.Second)

		Expect(tl.Phases()).To(Equal([]boottime.Phase{{Name: boottime.Backlog, Duration: 30 * time.Second}}))
		Expect(tl.Total()).To(Equal(35 * time.Second))
	})

	It("ignores a zero or future start", func() {
		tl.MeasureSince(boottime.Backlog, time.Time{})
		tl.MeasureSince(boottime.Backlog, clock.now().Add(time.Minute))

		Expect(tl.Phases()).To(BeEmpty())
	})

	It("does nothing on a nil timeline", func() {
		var nilTL *boottime.Timeline
		Expect(func() {
			nilTL.Measure(boottime.Clone)()
			nilTL.MeasureSince(boottime.Backlog, time.Now())
		}).NotTo(Panic())
		Expect(nilTL.Phases()).To(BeNil())
		Expect(nilTL.Total()).To(BeZero())
	})
})

var _ = Describe("Summary", func() {
	phases := []boottime.Phase{
		{Name: boottime.Clone, Duration: 1200 * time.Millisecond},
		{Name: boottime.GuestConfig, Duration: 40 * time.Millisecond},
		{Name: boottime.VMCreate, Duration: 9200 * time.Millisecond},
		{Name: boottime.Dependencies, Duration: 25400 * time.Millisecond},
	}

	It("names the phases a person can act on and leaves out the short ones", func() {
		Expect(boottime.Summary(boottime.KindStart, 41*time.Second, phases)).
			To(Equal("booted in 41s (clone 1.2s, vm_create 9.2s, dependencies 25s)"))
	})

	It("says how a session resumed", func() {
		Expect(boottime.Summary(boottime.KindSnapshotResume, 3*time.Second, nil)).
			To(Equal("resumed from snapshot in 3.0s"))
		Expect(boottime.Summary(boottime.KindColdResume, 75*time.Second, nil)).
			To(Equal("resumed on a new VM in 1m15s"))
	})

	It("gives each phase a log attribute in milliseconds", func() {
		attrs := boottime.LogAttrs(41*time.Second, phases[:1])
		Expect(attrs).To(Equal([]slog.Attr{
			slog.Int64("total_ms", 41000),
			slog.Int64("clone_ms", 1200),
		}))
	})
})
