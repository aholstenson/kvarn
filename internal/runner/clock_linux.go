//go:build linux

package runner

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// setClock sets the guest's wall clock. Only the runner can do it: setting
// the clock needs CAP_SYS_TIME, and the guest has no other source of time.
func setClock(t time.Time) error {
	ts := unix.NsecToTimespec(t.UnixNano())
	if err := unix.ClockSettime(unix.CLOCK_REALTIME, &ts); err != nil {
		return fmt.Errorf("set clock: %w", err)
	}
	return nil
}
