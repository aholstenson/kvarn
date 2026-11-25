package local

import (
	"runtime"
	"sync"
)

// lockedThread runs functions on one goroutine that is locked to one OS
// thread for the life of the process.
//
// The QEMU provider starts QEMU with a parent-death signal, so that a QEMU
// dies with the process that started it. Linux sends that signal when the
// thread that forked the child exits, not when the process exits
// (golang/go#27505), and the Go runtime moves goroutines between threads at
// will. Every QEMU therefore forks from this one thread. Its goroutine never
// returns and never unlocks, so the thread lives until the process exits.
type lockedThread struct {
	once sync.Once
	reqs chan func()
}

// run calls fn on the locked thread and returns when fn returns.
func (t *lockedThread) run(fn func()) {
	t.once.Do(func() {
		t.reqs = make(chan func())
		go t.loop(t.reqs)
	})
	done := make(chan struct{})
	t.reqs <- func() {
		defer close(done)
		fn()
	}
	<-done
}

func (t *lockedThread) loop(reqs <-chan func()) {
	runtime.LockOSThread()
	for fn := range reqs {
		fn()
	}
}
