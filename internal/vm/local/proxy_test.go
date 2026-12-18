//go:build darwin || linux

package local_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"

	"github.com/aholstenson/kvarn/internal/egress/link"
	egressproxy "github.com/aholstenson/kvarn/internal/egress/proxy"
	"github.com/aholstenson/kvarn/internal/vm"
	"github.com/aholstenson/kvarn/internal/vm/local"
)

var _ = Describe("gateway services", func() {
	var (
		ctx    context.Context
		netw   *link.Network
		ca     *egressproxy.CA
		gitter http.Handler
	)

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)

		ep := channel.New(16, 1500, tcpip.LinkAddress("\x02\x00\x00\x00\x00\x01"))
		var err error
		netw, err = link.New(link.Config{Endpoint: ep})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(netw.Close)

		ca, err = egressproxy.GenerateCA()
		Expect(err).NotTo(HaveOccurred())
		gitter = http.NotFoundHandler()
	})

	It("binds the git endpoint on its port", func() {
		Expect(local.StartProxy(ctx, netw, ca, vm.NetworkConfig{GitHandler: gitter, GitPort: 4418})).To(Succeed())

		By("leaving the port taken")
		_, err := netw.Listen(4418)
		Expect(err).To(HaveOccurred())
	})

	It("does not bind the git port without a handler", func() {
		Expect(local.StartProxy(ctx, netw, ca, vm.NetworkConfig{GitPort: 4418})).To(Succeed())

		ln, err := netw.Listen(4418)
		Expect(err).NotTo(HaveOccurred())
		Expect(ln.Close()).To(Succeed())
	})

	It("refuses a project port that the git endpoint uses", func() {
		err := local.StartProxy(ctx, netw, ca, vm.NetworkConfig{
			GitHandler:   gitter,
			GitPort:      4418,
			AllowedHosts: []egressproxy.Rule{{Host: "git.example.com", Ports: []uint16{4418}}},
		})
		Expect(err).To(MatchError(ContainSubstring("the git endpoint")))
	})

	It("refuses a cache on the git port", func() {
		err := local.StartProxy(ctx, netw, ca, vm.NetworkConfig{
			NixCacheHandler: http.NotFoundHandler(),
			NixCachePort:    4418,
			GitHandler:      gitter,
			GitPort:         4418,
		})
		Expect(err).To(MatchError(ContainSubstring("the Nix binary cache")))
	})
})
