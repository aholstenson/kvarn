package local_test

import (
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

var _ = Describe("LockedThread", func() {
	It("runs a function and returns after it", func() {
		var t local.LockedThread
		ran := false
		t.Run(func() { ran = true })
		Expect(ran).To(BeTrue())
	})

	It("runs calls from many goroutines one at a time", func() {
		var t local.LockedThread
		var active, peak, total atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				t.Run(func() {
					n := active.Add(1)
					if n > peak.Load() {
						peak.Store(n)
					}
					total.Add(1)
					active.Add(-1)
				})
			}()
		}
		wg.Wait()
		Expect(total.Load()).To(Equal(int32(20)))
		Expect(peak.Load()).To(Equal(int32(1)))
	})
})
