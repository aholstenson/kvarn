package proxy_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/egress/proxy"
)

var _ = Describe("Leaf certificates", func() {
	var (
		ca  *proxy.CA
		now time.Time
	)

	BeforeEach(func() {
		var err error
		ca, err = proxy.GenerateCA()
		Expect(err).NotTo(HaveOccurred())
		now = time.Now()
		proxy.SetCAClockForTest(ca, func() time.Time { return now })
	})

	It("serves the cached leaf while it has time left", func() {
		first, err := ca.LeafCert("example.com")
		Expect(err).NotTo(HaveOccurred())
		now = now.Add(2 * time.Hour)
		second, err := ca.LeafCert("example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(second).To(BeIdenticalTo(first))
	})

	It("issues a new leaf well before the cached one expires", func() {
		first, err := ca.LeafCert("example.com")
		Expect(err).NotTo(HaveOccurred())
		now = now.Add(21 * time.Hour)
		second, err := ca.LeafCert("example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(second).NotTo(BeIdenticalTo(first))
		Expect(second.Leaf.NotBefore).To(BeTemporally(">", first.Leaf.NotBefore))
	})

	It("never issues a leaf that outlives the CA", func() {
		now = now.Add(12 * time.Hour)
		leaf, err := ca.LeafCert("example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(leaf.Leaf.NotAfter).To(Equal(ca.NotAfter()))
	})
})
