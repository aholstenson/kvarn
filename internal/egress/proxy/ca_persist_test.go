package proxy_test

import (
	"crypto/x509"
	"encoding/pem"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/aholstenson/kvarn/internal/egress/proxy"
)

var _ = Describe("CA persistence", func() {
	It("loads a CA that signs leaves the original certificate verifies", func() {
		ca, err := proxy.GenerateCA()
		Expect(err).NotTo(HaveOccurred())
		keyPEM, err := ca.KeyPEM()
		Expect(err).NotTo(HaveOccurred())

		loaded, err := proxy.LoadCA(ca.CertPEM(), keyPEM)
		Expect(err).NotTo(HaveOccurred())
		Expect(loaded.CertPEM()).To(Equal(ca.CertPEM()))
		Expect(loaded.NotAfter()).To(Equal(ca.NotAfter()))

		leaf, err := loaded.LeafCert("example.com")
		Expect(err).NotTo(HaveOccurred())
		parsed, err := x509.ParseCertificate(leaf.Certificate[0])
		Expect(err).NotTo(HaveOccurred())

		block, _ := pem.Decode(ca.CertPEM())
		root, err := x509.ParseCertificate(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		pool := x509.NewCertPool()
		pool.AddCert(root)
		_, err = parsed.Verify(x509.VerifyOptions{Roots: pool, DNSName: "example.com"})
		Expect(err).NotTo(HaveOccurred())
	})

	It("refuses a key from another CA", func() {
		a, err := proxy.GenerateCA()
		Expect(err).NotTo(HaveOccurred())
		b, err := proxy.GenerateCA()
		Expect(err).NotTo(HaveOccurred())
		keyPEM, err := b.KeyPEM()
		Expect(err).NotTo(HaveOccurred())

		_, err = proxy.LoadCA(a.CertPEM(), keyPEM)
		Expect(err).To(MatchError(ContainSubstring("does not match")))
	})

	It("refuses input that is not PEM", func() {
		_, err := proxy.LoadCA([]byte("nope"), []byte("nope"))
		Expect(err).To(HaveOccurred())
	})
})
