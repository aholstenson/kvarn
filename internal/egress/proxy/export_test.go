package proxy

import "time"

// SetCAClockForTest replaces the clock a CA issues and checks leaf
// certificates against.
func SetCAClockForTest(c *CA, now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}
