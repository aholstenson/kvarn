package runner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/dispatch"
	"github.com/aholstenson/kvarn/internal/sandbox"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

// An edit or a write with stale anchors fails with the file as it is now, so
// the agent re-anchors without another read. The bridge carries an error only
// as text, so this is exercised through the real bridge and the real command
// loop: a handler test would see the connect error detail that the bridge
// drops.
var _ = Describe("file errors over the bridge", func() {
	var (
		bridge *http.Server
		proxy  *sandbox.BridgeProxy
		cancel context.CancelFunc
		ctx    context.Context
		dir    string
	)

	BeforeEach(func() {
		registry := dispatch.NewRegistry()
		pr, err := registry.Register("snapshot-token")
		Expect(err).NotTo(HaveOccurred())

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		mux := http.NewServeMux()
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, dispatch.NewHandler(registry))
		connecthttp.Mount(mux, bridgeRPC)
		bridge = &http.Server{Handler: h2c.NewHandler(mux, &http2.Server{})}
		go bridge.Serve(listener)

		ctx, cancel = context.WithCancel(context.Background())
		go connectToOrchestrator(ctx, http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()), "snapshot-token")

		Eventually(pr.DoneCh, "5s").Should(BeClosed())
		proxy = sandbox.NewBridgeProxy(pr.CommandCh, pr.ResultCh, pr.OutputCh, pr)

		dir = GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\ntwo\n"), 0o644)).To(Succeed())
	})

	AfterEach(func() {
		cancel()
		bridge.Close()
	})

	It("sends the file as it is now with an anchor mismatch", func() {
		_, err := proxy.EditFile(ctx, &v1.EditFileRequest{
			WorkingDir: dir,
			Path:       "a.txt",
			Operations: []*v1.EditOperation{
				{Op: v1.EditOp_EDIT_OP_REPLACE, Hash: "nosuchanchor", Lines: []string{"x"}},
			},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("anchor_mismatch"))

		serr, ok := errors.AsType[*sandbox.SnapshotError](err)
		Expect(ok).To(BeTrue(), "error %v carries no snapshot", err)
		Expect(serr.Snapshot.TotalLines).To(Equal(int32(2)))
		Expect(serr.Snapshot.Lines).To(HaveLen(2))
		Expect(serr.Snapshot.Lines[1].Content).To(Equal("two"))
	})

	It("sends the file as it is now with a version conflict on a write", func() {
		_, err := proxy.WriteFile(ctx, &v1.WriteFileRequest{
			WorkingDir:      dir,
			Path:            "a.txt",
			Content:         []byte("new\n"),
			ExpectedVersion: "stale",
		})
		Expect(err).To(HaveOccurred())

		serr, ok := errors.AsType[*sandbox.SnapshotError](err)
		Expect(ok).To(BeTrue(), "error %v carries no snapshot", err)
		Expect(serr.Snapshot.Lines).To(HaveLen(2))
	})

	It("sends no snapshot with an error that has none", func() {
		_, err := proxy.ReadFile(ctx, &v1.ReadFileRequest{WorkingDir: dir, Path: "../outside.txt"})
		Expect(err).To(HaveOccurred())

		_, ok := errors.AsType[*sandbox.SnapshotError](err)
		Expect(ok).To(BeFalse())
	})
})
