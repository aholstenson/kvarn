package dispatch_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/dispatch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

var _ = Describe("Handler streaming", func() {
	var (
		registry *dispatch.Registry
		client   kvarnv1connect.BridgeServiceClient
		listener net.Listener
		server   *http.Server
	)

	BeforeEach(func() {
		registry = dispatch.NewRegistry()
		handler := dispatch.NewHandler(registry)

		var err error
		listener, err = net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		mux := http.NewServeMux()
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, handler)
		connecthttp.Mount(mux, bridgeRPC)

		server = &http.Server{
			Handler: h2c.NewHandler(mux, &http2.Server{}),
		}
		go server.Serve(listener)

		client = kvarnv1connect.NewBridgeServiceClient(connect.NewClient(connecthttp.NewTransport(
			http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()),
			connecthttp.WithReadMaxBytes(0),
		)))
	})

	AfterEach(func() {
		server.Close()
	})

	Describe("DownloadFile", func() {
		It("streams file data", func() {
			pr, err := registry.Register("dl-token")
			Expect(err).NotTo(HaveOccurred())

			content := "hello world streaming download"
			t := &dispatch.PendingTransfer{
				Reader: io.NopCloser(strings.NewReader(content)),
				Meta: &v1.FileStreamStart{
					TransferId: "dl-1",
					Path:       "/tmp/test.tar",
					Size:       int64(len(content)),
					Mode:       0o644,
				},
				Done: make(chan struct{}),
			}
			pr.RegisterTransfer("dl-1", t)

			stream, err := client.DownloadFile(context.Background(), &v1.DownloadFileRequest{
				TransferId: "dl-1",
				Token:      "dl-token",
			})
			Expect(err).NotTo(HaveOccurred())
			defer stream.Close()

			// First chunk should be start metadata.
			first, err := stream.Receive()
			Expect(err).NotTo(HaveOccurred())
			start := first.GetStart()
			Expect(start).NotTo(BeNil())
			Expect(start.Path).To(Equal("/tmp/test.tar"))
			Expect(start.Size).To(Equal(int64(len(content))))

			// Subsequent chunks should be data.
			var received []byte
			var streamErr error
			for {
				msg, err := stream.Receive()
				if err != nil {
					streamErr = err
					break
				}
				data := msg.GetData()
				Expect(data).NotTo(BeNil())
				received = append(received, data...)
			}
			if errors.Is(streamErr, io.EOF) {
				streamErr = nil
			}
			Expect(streamErr).NotTo(HaveOccurred())
			Expect(string(received)).To(Equal(content))
		})

		It("returns error for unknown token", func() {
			stream, err := client.DownloadFile(context.Background(), &v1.DownloadFileRequest{
				TransferId: "dl-1",
				Token:      "nonexistent",
			})
			if err != nil {
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			} else {
				// Error may come on first Receive for server-streaming RPCs.
				defer stream.Close()
				_, err := stream.Receive()
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			}
		})

		It("returns error for unknown transfer ID", func() {
			_, err := registry.Register("dl-token-2")
			Expect(err).NotTo(HaveOccurred())

			stream, err := client.DownloadFile(context.Background(), &v1.DownloadFileRequest{
				TransferId: "nonexistent",
				Token:      "dl-token-2",
			})
			if err != nil {
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			} else {
				defer stream.Close()
				_, err := stream.Receive()
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
			}
		})

		It("handles large file chunking", func() {
			pr, err := registry.Register("dl-token-3")
			Expect(err).NotTo(HaveOccurred())

			// Create data larger than one chunk (512KB).
			bigData := strings.Repeat("x", 1024*1024)
			t := &dispatch.PendingTransfer{
				Reader: io.NopCloser(strings.NewReader(bigData)),
				Meta: &v1.FileStreamStart{
					TransferId: "dl-big",
					Path:       "/tmp/big.tar",
					Size:       int64(len(bigData)),
				},
				Done: make(chan struct{}),
			}
			pr.RegisterTransfer("dl-big", t)

			stream, err := client.DownloadFile(context.Background(), &v1.DownloadFileRequest{
				TransferId: "dl-big",
				Token:      "dl-token-3",
			})
			Expect(err).NotTo(HaveOccurred())
			defer stream.Close()

			// Skip start.
			first, err := stream.Receive()
			Expect(err).NotTo(HaveOccurred())
			Expect(first.GetStart()).NotTo(BeNil())

			// Count data chunks — should be more than one.
			chunkCount := 0
			var received []byte
			var streamErr error
			for {
				msg, err := stream.Receive()
				if err != nil {
					streamErr = err
					break
				}
				data := msg.GetData()
				if data != nil {
					chunkCount++
					received = append(received, data...)
				}
			}
			if errors.Is(streamErr, io.EOF) {
				streamErr = nil
			}
			Expect(streamErr).NotTo(HaveOccurred())
			Expect(chunkCount).To(BeNumerically(">", 1))
			Expect(string(received)).To(Equal(bigData))
		})

		It("propagates reader errors", func() {
			pr, err := registry.Register("dl-token-4")
			Expect(err).NotTo(HaveOccurred())

			t := &dispatch.PendingTransfer{
				Reader: io.NopCloser(&errorReader{err: fmt.Errorf("disk read error"), afterBytes: 10}),
				Meta: &v1.FileStreamStart{
					TransferId: "dl-err",
					Path:       "/tmp/err.tar",
				},
				Done: make(chan struct{}),
			}
			pr.RegisterTransfer("dl-err", t)

			stream, err := client.DownloadFile(context.Background(), &v1.DownloadFileRequest{
				TransferId: "dl-err",
				Token:      "dl-token-4",
			})
			Expect(err).NotTo(HaveOccurred())
			defer stream.Close()

			// Should get start, then an error during data.
			_, err = stream.Receive() // start
			Expect(err).NotTo(HaveOccurred())
			// Drain — eventually should see the error.
			var streamErr error
			for {
				_, err := stream.Receive()
				if err != nil {
					streamErr = err
					break
				}
			}
			if errors.Is(streamErr, io.EOF) {
				streamErr = nil
			}
			Expect(streamErr).To(HaveOccurred())
		})
	})

	Describe("UploadFile", func() {
		It("receives file data", func() {
			pr, err := registry.Register("ul-token")
			Expect(err).NotTo(HaveOccurred())

			pr2, pw := io.Pipe()
			t := &dispatch.PendingTransfer{
				Writer: pw,
				Meta: &v1.FileStreamStart{
					TransferId: "ul-1",
					Path:       "/tmp/upload.tar",
				},
				Done: make(chan struct{}),
			}
			pr.RegisterTransfer("ul-1", t)

			// Read from pipe in background.
			receivedCh := make(chan string, 1)
			go func() {
				data, _ := io.ReadAll(pr2)
				receivedCh <- string(data)
			}()

			stream, err := client.UploadFile(context.Background())
			Expect(err).NotTo(HaveOccurred())
			err = stream.Send(&v1.FileStreamChunk{
				Payload: &v1.FileStreamChunk_Start{Start: &v1.FileStreamStart{
					TransferId: "ul-1",
					Token:      "ul-token",
					Path:       "/tmp/upload.tar",
				}},
			})
			Expect(err).NotTo(HaveOccurred())

			content := "uploaded data"
			err = stream.Send(&v1.FileStreamChunk{
				Payload: &v1.FileStreamChunk_Data{Data: []byte(content)},
			})
			Expect(err).NotTo(HaveOccurred())

			resp, err := stream.CloseAndReceive()
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.BytesWritten).To(Equal(int64(len(content))))

			Eventually(receivedCh).Should(Receive(Equal(content)))
		})

		It("rejects first chunk without start metadata", func() {
			stream, err := client.UploadFile(context.Background())
			Expect(err).NotTo(HaveOccurred())
			err = stream.Send(&v1.FileStreamChunk{
				Payload: &v1.FileStreamChunk_Data{Data: []byte("data")},
			})
			Expect(err).NotTo(HaveOccurred())

			_, err = stream.CloseAndReceive()
			Expect(err).To(HaveOccurred())
		})

		It("returns error for unknown token in start", func() {
			stream, err := client.UploadFile(context.Background())
			Expect(err).NotTo(HaveOccurred())
			err = stream.Send(&v1.FileStreamChunk{
				Payload: &v1.FileStreamChunk_Start{Start: &v1.FileStreamStart{
					TransferId: "ul-x",
					Token:      "nonexistent",
				}},
			})
			Expect(err).NotTo(HaveOccurred())

			_, err = stream.CloseAndReceive()
			Expect(err).To(HaveOccurred())
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		})
	})
})

var _ = Describe("Register", func() {
	var (
		registry *dispatch.Registry
		client   kvarnv1connect.BridgeServiceClient
		server   *http.Server
		ctx      context.Context
		cancel   context.CancelFunc
	)

	BeforeEach(func() {
		registry = dispatch.NewRegistry()
		handler := dispatch.NewHandler(registry, dispatch.WithHeartbeatInterval(50*time.Millisecond))

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())

		mux := http.NewServeMux()
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, handler)
		connecthttp.Mount(mux, bridgeRPC)
		server = &http.Server{Handler: h2c.NewHandler(mux, &http2.Server{})}
		go server.Serve(listener)

		client = kvarnv1connect.NewBridgeServiceClient(connect.NewClient(connecthttp.NewTransport(
			http.DefaultClient,
			fmt.Sprintf("http://%s", listener.Addr().String()),
			connecthttp.WithReadMaxBytes(0),
		)))
		ctx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		cancel()
		server.Close()
	})

	// register opens a Register stream and reads its first message, which is
	// where the host's verdict arrives.
	register := func(ctx context.Context, token, secret string) (kvarnv1connect.BridgeServiceRegisterClientStream, error) {
		stream, err := client.Register(ctx, &v1.RegisterRequest{Token: token, ReconnectSecret: secret})
		if err != nil {
			return stream, err
		}
		first, err := stream.Receive()
		if err != nil {
			stream.Close()
			return stream, err
		}
		Expect(first.GetHeartbeat()).NotTo(BeNil(), "the first message confirms the registration")
		return stream, nil
	}

	It("confirms a registration with a heartbeat and keeps sending them", func() {
		pr, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		stream, err := register(ctx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		defer stream.Close()
		Expect(pr.DoneCh).To(BeClosed())
		Eventually(pr.IsConnected).Should(BeTrue())

		next, err := stream.Receive()
		Expect(err).NotTo(HaveOccurred())
		Expect(next.GetHeartbeat()).NotTo(BeNil())
	})

	It("accepts the runner again with its reconnect secret after the stream ends", func() {
		pr, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		firstCtx, firstCancel := context.WithCancel(ctx)
		_, err = register(firstCtx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		gone := pr.Disconnected()
		firstCancel()
		Eventually(gone).Should(BeClosed())
		Eventually(pr.IsConnected).Should(BeFalse())

		stream, err := register(ctx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		defer stream.Close()
		Eventually(pr.IsConnected).Should(BeTrue())

		// The new stream carries commands for the same runner.
		pr.CommandCh <- &v1.RunnerCommand{CommandId: "after-reconnect"}
		Eventually(func() string {
			msg, err := stream.Receive()
			if err != nil {
				return err.Error()
			}
			return msg.GetCommandId()
		}).Should(Equal("after-reconnect"))
	})

	It("refuses a registration with the wrong reconnect secret", func() {
		_, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		firstCtx, firstCancel := context.WithCancel(ctx)
		_, err = register(firstCtx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		firstCancel()

		_, err = register(ctx, "tok", "guess")
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
	})

	It("refuses the bootstrap token alone once a reconnect secret is recorded", func() {
		_, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		firstCtx, firstCancel := context.WithCancel(ctx)
		_, err = register(firstCtx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		firstCancel()

		_, err = register(ctx, "tok", "")
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
	})

	It("lets the runner with the secret take over a stream the host still holds", func() {
		pr, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		old, err := register(ctx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		defer old.Close()
		oldGone := pr.Disconnected()

		stream, err := register(ctx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		defer stream.Close()

		// Callers of the replaced stream are told it is gone, and the runner
		// is attached on the new one.
		Expect(oldGone).To(BeClosed())
		Expect(pr.IsConnected()).To(BeTrue())
		Consistently(pr.Disconnected(), "200ms").ShouldNot(BeClosed())
	})

	It("refuses a second runner on a token without a reconnect secret", func() {
		_, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		first, err := register(ctx, "tok", "")
		Expect(err).NotTo(HaveOccurred())
		defer first.Close()

		_, err = register(ctx, "tok", "")
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeAlreadyExists))
	})

	It("drops a command left over from a stream that ended", func() {
		pr, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())

		firstCtx, firstCancel := context.WithCancel(ctx)
		_, err = register(firstCtx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		firstCancel()
		Eventually(pr.IsConnected).Should(BeFalse())

		pr.CommandCh <- &v1.RunnerCommand{CommandId: "stale"}

		stream, err := register(ctx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		defer stream.Close()

		pr.CommandCh <- &v1.RunnerCommand{CommandId: "fresh"}
		var ids []string
		Eventually(func() []string {
			msg, err := stream.Receive()
			if err == nil && msg.GetCommandId() != "" {
				ids = append(ids, msg.GetCommandId())
			}
			return ids
		}).Should(ContainElement("fresh"))
		Expect(ids).NotTo(ContainElement("stale"))
	})

	It("accepts a runner of an earlier process through Restore", func() {
		pr, err := registry.Register("tok")
		Expect(err).NotTo(HaveOccurred())
		firstCtx, firstCancel := context.WithCancel(ctx)
		_, err = register(firstCtx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		firstCancel()
		verifier := pr.ReconnectVerifier()
		Expect(verifier).To(HaveLen(32))

		// A new process knows the token and the verifier, not the secret.
		registry.Remove("tok")
		restored, err := registry.Restore("tok", verifier)
		Expect(err).NotTo(HaveOccurred())

		_, err = register(ctx, "tok", "guess")
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))

		stream, err := register(ctx, "tok", "secret")
		Expect(err).NotTo(HaveOccurred())
		defer stream.Close()
		Expect(restored.DoneCh).To(BeClosed())
	})
})

// errorReader returns afterBytes bytes of 'x' then returns the given error.
type errorReader struct {
	err        error
	afterBytes int
	read       int
}

func (r *errorReader) Read(p []byte) (int, error) {
	if r.read >= r.afterBytes {
		return 0, r.err
	}
	n := len(p)
	remaining := r.afterBytes - r.read
	if n > remaining {
		n = remaining
	}
	for i := range n {
		p[i] = 'x'
	}
	r.read += n
	return n, nil
}
