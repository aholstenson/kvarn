//go:build darwin || linux

package local

import (
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"

	"golang.org/x/sys/unix"
)

// Linux vhost-vsock CIDs and host vsock ports are global to the host, and
// several kvarn processes can start VMs on one host at the same time. A
// suspended VM also keeps its CID and port in its snapshot, and nothing holds
// them while it sleeps, so a new VM that takes either one makes the resume
// fall back to a slow cold boot. No process knows what the others picked, so
// a new VM picks both at random from a range large enough that a repeat is
// improbable, and checks each choice with the kernel.
const (
	// vsockRandomMin keeps clear of the low CIDs and ports that other tools
	// count up from.
	vsockRandomMin = 1 << 16
	// vsockRandomMax keeps the value a positive int32, which some tools
	// that read a CID or port expect.
	vsockRandomMax = 1 << 31
	// vsockPickAttempts bounds the retries. In a range of two thousand
	// million values, even one failed attempt is improbable.
	vsockPickAttempts = 32
)

// randomVsockID returns a random CID or port in [vsockRandomMin,
// vsockRandomMax).
func randomVsockID() uint32 {
	return vsockRandomMin + rand.Uint32N(vsockRandomMax-vsockRandomMin)
}

// pickGuestCID returns a guest CID for a new VM. next gives candidates,
// taken tells whether a VM of this Provider holds a CID, and probe asks the
// kernel whether a CID is free on the host.
func pickGuestCID(next func() uint32, taken func(uint32) bool, probe func(uint32) (bool, error)) (uint32, error) {
	for range vsockPickAttempts {
		cid := next()
		if taken(cid) {
			continue
		}
		free, err := probe(cid)
		if err != nil {
			// QEMU opens the same device and refuses a CID in use with a
			// clear error, so a probe that cannot run is no reason to stop.
			slog.Warn("could not check the vsock CID; QEMU checks it at start", "cid", cid, "error", err)
			return cid, nil
		}
		if free {
			return cid, nil
		}
	}
	return 0, fmt.Errorf("found no free vsock CID in %d attempts", vsockPickAttempts)
}

// listenVsockPort binds a random host vsock port for the runner of a new VM
// and returns the listener and the port. The port is bound before the seed
// ISO that tells the guest about it is written, so no other VM can take it
// in between. next gives candidates, taken tells whether a VM of this
// Provider has a port, and listen binds one.
func listenVsockPort(next func() uint32, taken func(uint32) bool, listen func(uint32) (net.Listener, error)) (net.Listener, uint32, error) {
	for range vsockPickAttempts {
		port := next()
		if taken(port) {
			continue
		}
		ln, err := listen(port)
		if errors.Is(err, unix.EADDRINUSE) {
			continue
		}
		if err != nil {
			return nil, 0, fmt.Errorf("vsock listen: %w", err)
		}
		return ln, port, nil
	}
	return nil, 0, fmt.Errorf("found no free vsock port in %d attempts", vsockPickAttempts)
}
