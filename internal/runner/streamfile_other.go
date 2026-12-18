//go:build unix && !linux

package runner

// openNoFollow opens path, which checkStreamPath accepted, so that a symlink
// in any component makes the open fail. Only Linux has openat2, so other
// systems use the component walk.
func openNoFollow(path string, flags int, perm uint32) (int, error) {
	return openWalk(path, flags, perm)
}
