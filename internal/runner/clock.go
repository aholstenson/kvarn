//go:build !linux

package runner

import (
	"errors"
	"time"
)

// setClock is only supported in the Linux guest.
func setClock(time.Time) error {
	return errors.ErrUnsupported
}
