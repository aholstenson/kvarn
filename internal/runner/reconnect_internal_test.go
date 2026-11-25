package runner

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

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

// breakableListener lets a test cut every bridge connection at once, the way
// a VM restore resets every vsock connection, and refuse new ones for a while.
type breakableListener struct {
	net.Listener

	mu     sync.Mutex
	conns  []net.Conn
	refuse bool
}

func (l *breakableListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		if l.refuse {
			l.mu.Unlock()
			c.Close()
			continue
		}
		l.conns = append(l.conns, c)
		l.mu.Unlock()
		return c, nil
	}
}

// cut closes every open connection. With refuse set, new connections are
// closed as they arrive until allow is called.
func (l *breakableListener) cut(refuse bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refuse = refuse
	for _, c := range l.conns {
		c.Close()
	}
	l.conns = nil
}

func (l *breakableListener) allow() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refuse = false
}

// testTimings makes the reconnect loop fast enough for a test.
func testTimings() bridgeTimings {
	t := defaultBridgeTimings
	t.reconnectBaseDelay = 10 * time.Millisecond
	t.reconnectMaxDelay = 50 * time.Millisecond
	t.idleTimeout = time.Second
	t.firstRegisterDelay = 50 * time.Millisecond
	t.processEventDelay = 50 * time.Millisecond
	return t
}

// startRunner runs the runner's bridge in the background and returns the
// channel its result arrives on. The runner is stopped and waited for when
// the spec ends.
func startRunner(addr, token string, timings bridgeTimings) <-chan error {
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runErr <- connectWithTimings(ctx, &http.Client{Transport: &http.Transport{}},
			fmt.Sprintf("http://%s", addr), token, timings)
	}()
	DeferCleanup(func() {
		cancel()
		Eventually(done, "10s").Should(BeClosed())
	})
	return runErr
}

var _ = Describe("bridge reconnect", func() {
	var (
		server   *http.Server
		listener *breakableListener
		pr       *dispatch.PendingRunner
		proxy    *sandbox.BridgeProxy
		ctx      context.Context
		runErr   <-chan error
		timings  bridgeTimings
	)

	// start connects the runner. Specs that need other limits change timings
	// before they call it.
	start := func() {
		runErr = startRunner(listener.Addr().String(), "reconnect-token", timings)
		Eventually(pr.DoneCh, "5s").Should(BeClosed())
		proxy = sandbox.NewBridgeProxy(pr.CommandCh, pr.ResultCh, pr.OutputCh, pr)
	}

	BeforeEach(func() {
		timings = testTimings()
		ctx = context.Background()

		registry := dispatch.NewRegistry()
		var err error
		pr, err = registry.Register("reconnect-token")
		Expect(err).NotTo(HaveOccurred())

		inner, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		listener = &breakableListener{Listener: inner}

		mux := http.NewServeMux()
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC,
			dispatch.NewHandler(registry, dispatch.WithHeartbeatInterval(100*time.Millisecond)))
		connecthttp.Mount(mux, bridgeRPC)
		server = &http.Server{Handler: h2c.NewHandler(mux, &http2.Server{})}
		go server.Serve(listener)
		DeferCleanup(server.Close)
	})

	It("registers again after the stream breaks, and its shell sessions survive", func() {
		start()
		sess, err := proxy.CreateSession(ctx, &v1.CreateSessionRequest{})
		Expect(err).NotTo(HaveOccurred())
		_, err = proxy.SessionExec(ctx, &v1.SessionExecRequest{
			SessionId: sess.SessionId,
			Command:   "export KVARN_RECONNECT_MARK=survived",
		}, nil)
		Expect(err).NotTo(HaveOccurred())

		gone := pr.Disconnected()
		listener.cut(false)
		Eventually(gone, "5s").Should(BeClosed())
		Eventually(pr.IsConnected, "5s").Should(BeTrue())

		resp, err := proxy.SessionExec(ctx, &v1.SessionExecRequest{
			SessionId: sess.SessionId,
			Command:   "echo $KVARN_RECONNECT_MARK",
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Stdout).To(ContainSubstring("survived"))
		Consistently(runErr, "200ms").ShouldNot(Receive())
	})

	It("keeps trying while the host refuses it, and comes back when it accepts", func() {
		start()
		listener.cut(true)
		Eventually(pr.IsConnected, "5s").Should(BeFalse())
		Consistently(runErr, "300ms").ShouldNot(Receive())

		listener.allow()
		Eventually(pr.IsConnected, "5s").Should(BeTrue())
		resp, err := proxy.Exec(ctx, &v1.ExecRequest{Command: "echo", Args: []string{"back"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Stdout).To(ContainSubstring("back"))
	})

	It("reports a process exit that happened while the bridge was down", func() {
		start()
		exited := make(chan int32, 1)
		_, err := proxy.StartProcess(ctx, &v1.StartProcessRequest{
			ProcessId: "reconnect-proc",
			Command:   "sleep 0.5; exit 3",
		}, nil, func(code int32, _ error) { exited <- code })
		Expect(err).NotTo(HaveOccurred())

		listener.cut(true)
		Eventually(pr.IsConnected, "5s").Should(BeFalse())
		// Long enough for the process to end while nothing can be reported.
		time.Sleep(time.Second)
		Expect(exited).NotTo(Receive())

		listener.allow()
		Eventually(exited, "5s").Should(Receive(Equal(int32(3))))
	})

	It("gives up after its reconnect attempts when the host is gone", func() {
		timings.reconnectAttempts = 3
		start()
		server.Close()

		var err error
		Eventually(runErr, "5s").Should(Receive(&err))
		Expect(err).To(MatchError(ContainSubstring("registering again failed after 3 attempts")))
	})
})

// silentBridge accepts a Register, confirms it, and then sends nothing, which
// is how a stream looks from the guest when its connection died without an
// error reaching the runner.
type silentBridge struct {
	kvarnv1connect.UnimplementedBridgeServiceHandler
	registers atomic.Int32
}

func (s *silentBridge) Register(ctx context.Context, _ *v1.RegisterRequest, stream kvarnv1connect.BridgeServiceRegisterServerStream) error {
	s.registers.Add(1)
	if err := stream.Send(&v1.RunnerCommand{Command: &v1.RunnerCommand_Heartbeat{Heartbeat: &v1.Heartbeat{}}}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

var _ = Describe("a silent bridge stream", func() {
	It("is treated as lost and registered again", func() {
		timings := testTimings()
		timings.idleTimeout = 200 * time.Millisecond

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		silent := &silentBridge{}
		mux := http.NewServeMux()
		bridgeRPC := connect.NewServer()
		kvarnv1connect.RegisterBridgeServiceHandler(bridgeRPC, silent)
		connecthttp.Mount(mux, bridgeRPC)
		server := &http.Server{Handler: h2c.NewHandler(mux, &http2.Server{})}
		go server.Serve(listener)
		DeferCleanup(server.Close)

		startRunner(listener.Addr().String(), "silent-token", timings)

		Eventually(silent.registers.Load, "5s").Should(BeNumerically(">=", 2))
	})
})

var _ = Describe("reconnectDelay", func() {
	It("doubles from the base delay up to the cap", func() {
		t := testTimings()
		Expect(t.reconnectDelay(0)).To(Equal(10 * time.Millisecond))
		Expect(t.reconnectDelay(1)).To(Equal(20 * time.Millisecond))
		Expect(t.reconnectDelay(2)).To(Equal(40 * time.Millisecond))
		Expect(t.reconnectDelay(3)).To(Equal(50 * time.Millisecond))
		Expect(t.reconnectDelay(100)).To(Equal(50 * time.Millisecond))
	})
})
