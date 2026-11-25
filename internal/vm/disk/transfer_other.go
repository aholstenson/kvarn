//go:build !unix

package disk

func isCrossDevice(error) bool { return false }
