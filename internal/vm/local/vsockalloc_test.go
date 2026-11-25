//go:build darwin || linux

package local_test

import (
	"errors"
	"net"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"

	"github.com/aholstenson/kvarn/internal/vm/local"
)

// sequence returns a source of candidates that gives values in order.
func sequence(values ...uint32) func() uint32 {
	i := 0
	return func() uint32 {
		v := values[i%len(values)]
		i++
		return v
	}
}

// stubListener is a net.Listener that records its port and Close.
type stubListener struct {
	net.Listener
	port   uint32
	closed bool
}

func (l *stubListener) Close() error { l.closed = true; return nil }

var _ = Describe("vsock allocation", func() {
	none := func(uint32) bool { return false }

	Describe("RandomVsockID", func() {
		It("stays in the range that kvarn uses", func() {
			for range 10000 {
				v := local.RandomVsockID()
				Expect(v).To(BeNumerically(">=", 1<<16))
				Expect(v).To(BeNumerically("<", 1<<31))
			}
		})
	})

	Describe("PickGuestCID", func() {
		It("takes the first candidate the kernel reports free", func() {
			cid, err := local.PickGuestCID(sequence(70000), none, func(uint32) (bool, error) { return true, nil })
			Expect(err).NotTo(HaveOccurred())
			Expect(cid).To(Equal(uint32(70000)))
		})

		It("skips a CID that a VM of this provider holds", func() {
			var probed []uint32
			cid, err := local.PickGuestCID(sequence(70000, 70001),
				func(c uint32) bool { return c == 70000 },
				func(c uint32) (bool, error) { probed = append(probed, c); return true, nil })
			Expect(err).NotTo(HaveOccurred())
			Expect(cid).To(Equal(uint32(70001)))
			Expect(probed).To(Equal([]uint32{70001}))
		})

		It("skips a CID that another VM on the host holds", func() {
			cid, err := local.PickGuestCID(sequence(70000, 70001, 70002), none,
				func(c uint32) (bool, error) { return c == 70002, nil })
			Expect(err).NotTo(HaveOccurred())
			Expect(cid).To(Equal(uint32(70002)))
		})

		It("takes the candidate when the probe cannot run, because QEMU checks it again", func() {
			cid, err := local.PickGuestCID(sequence(70000), none,
				func(uint32) (bool, error) { return false, os.ErrPermission })
			Expect(err).NotTo(HaveOccurred())
			Expect(cid).To(Equal(uint32(70000)))
		})

		It("stops after a bounded number of attempts", func() {
			attempts := 0
			_, err := local.PickGuestCID(sequence(70000), none,
				func(uint32) (bool, error) { attempts++; return false, nil })
			Expect(err).To(MatchError(ContainSubstring("no free vsock CID")))
			Expect(attempts).To(Equal(32))
		})
	})

	Describe("ListenVsockPort", func() {
		listenOn := func(busy ...uint32) (func(uint32) (net.Listener, error), *[]uint32) {
			var tried []uint32
			return func(port uint32) (net.Listener, error) {
				tried = append(tried, port)
				for _, b := range busy {
					if b == port {
						return nil, os.NewSyscallError("bind", unix.EADDRINUSE)
					}
				}
				return &stubListener{port: port}, nil
			}, &tried
		}

		It("binds the first candidate and returns its port", func() {
			listen, _ := listenOn()
			ln, port, err := local.ListenVsockPort(sequence(80000), none, listen)
			Expect(err).NotTo(HaveOccurred())
			Expect(port).To(Equal(uint32(80000)))
			Expect(ln.(*stubListener).port).To(Equal(uint32(80000)))
		})

		It("tries another port when the kernel reports one in use", func() {
			listen, tried := listenOn(80000)
			_, port, err := local.ListenVsockPort(sequence(80000, 80001), none, listen)
			Expect(err).NotTo(HaveOccurred())
			Expect(port).To(Equal(uint32(80001)))
			Expect(*tried).To(Equal([]uint32{80000, 80001}))
		})

		It("skips a port that a VM of this provider has without a bind", func() {
			listen, tried := listenOn()
			_, port, err := local.ListenVsockPort(sequence(80000, 80001),
				func(p uint32) bool { return p == 80000 }, listen)
			Expect(err).NotTo(HaveOccurred())
			Expect(port).To(Equal(uint32(80001)))
			Expect(*tried).To(Equal([]uint32{80001}))
		})

		It("returns another bind error at once", func() {
			boom := errors.New("no vsock")
			attempts := 0
			_, _, err := local.ListenVsockPort(sequence(80000), none, func(uint32) (net.Listener, error) {
				attempts++
				return nil, boom
			})
			Expect(err).To(MatchError(boom))
			Expect(attempts).To(Equal(1))
		})

		It("stops after a bounded number of attempts", func() {
			listen, tried := listenOn(80000)
			_, _, err := local.ListenVsockPort(sequence(80000), none, listen)
			Expect(err).To(MatchError(ContainSubstring("no free vsock port")))
			Expect(*tried).To(HaveLen(32))
		})
	})
})
