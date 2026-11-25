//go:build !darwin && !linux

package disk

import "errors"

// CloneFile needs copy-on-write clones, which this OS does not offer here.
func CloneFile(_, _ string) error {
	return errors.ErrUnsupported
}
