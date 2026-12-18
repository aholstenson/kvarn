//go:build darwin || linux

package local

import "time"

// RunDir is a run directory, for unit tests.
type RunDir struct{ r *runDir }

// CreateRunDir makes and locks a new run directory in tmp.
func CreateRunDir(tmp string) (*RunDir, error) {
	r, err := createRunDir(tmp)
	if err != nil {
		return nil, err
	}
	return &RunDir{r: r}, nil
}

func (d *RunDir) Path() string      { return d.r.path }
func (d *RunDir) NewVMBase() string { return d.r.newVMBase() }
func (d *RunDir) TablePath() string { return d.r.path + "/" + runDirTableFile }

// LockDir takes the run directory lock of path, as a live owner holds it.
var LockDir = lockDir

// SweepRunDirs is exported for unit tests.
func SweepRunDirs(tmp string, now time.Time, reap func(dir string)) {
	sweepRunDirs(tmp, now, reap)
}

// RunDirOf returns the run directory a Provider made, creating it when there
// is none yet.
func RunDirOf(p *Provider) (string, error) {
	r, err := p.run.get()
	if err != nil {
		return "", err
	}
	return r.path, nil
}

// The vsock allocators, exported for unit tests with an injected random
// source, probe and listen function.
var (
	PickGuestCID    = pickGuestCID
	ListenVsockPort = listenVsockPort
	RandomVsockID   = randomVsockID
)

// StartProxy is exported for unit tests. It binds the egress proxy and the
// gateway services of cfg on n.
var StartProxy = startProxy
