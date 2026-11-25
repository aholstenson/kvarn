package session

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/boottime"
)

var _ = Describe("boot_timing payload codec", func() {
	It("round-trips the kind, the total and each phase in milliseconds", func() {
		in := BootTimingEvent{
			SessionID: "s1",
			Kind:      boottime.KindColdResume,
			Total:     41200 * time.Millisecond,
			Phases: []boottime.Phase{
				{Name: boottime.Admission, Duration: 300 * time.Millisecond},
				{Name: boottime.VMCreate, Duration: 9 * time.Second},
				{Name: boottime.Dependencies, Duration: 25 * time.Second},
			},
		}
		kind, payload, durable, err := encodeEvent(in)
		Expect(err).NotTo(HaveOccurred())
		Expect(durable).To(BeTrue())
		Expect(kind).To(Equal(kindBootTiming))

		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(in))
	})

	It("decodes a boot with no phases", func() {
		in := BootTimingEvent{SessionID: "s1", Kind: boottime.KindSnapshotResume, Total: time.Second}
		kind, payload, _, err := encodeEvent(in)
		Expect(err).NotTo(HaveOccurred())

		ev, err := decodeEvent(kind, payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(ev).To(Equal(in))
	})
})
