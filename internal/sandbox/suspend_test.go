package sandbox_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/dispatch"
	"github.com/aholstenson/kvarn/internal/sandbox"
	"github.com/aholstenson/kvarn/internal/vm"
)

// fakeRunner stands in for the guest runner on the far side of a real bridge.
// It registers with a token and reconnect secret and answers Exec and
// SetClock. Stopping it closes its connections, the way a VM restore resets
// every vsock connection.
type fakeRunner struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu    sync.Mutex
	clock time.Time
	// release, when set, holds an Exec of "slow" until it is closed, and
	// slowStarted is closed when that Exec arrives.
	release     chan struct{}
	slowStarted chan struct{}
	slowOnce    sync.Once
}

func startFakeRunner(addr, token, secret string, release chan struct{}) *fakeRunner {
	ctx, cancel := context.WithCancel(context.Background())
	transport := &http.Transport{}
	client := kvarnv1connect.NewBridgeServiceClient(connect.NewClient(connecthttp.NewTransport(
		&http.Client{Transport: transport}, "http://"+addr, connecthttp.WithReadMaxBytes(0),
	)))
	r := &fakeRunner{cancel: cancel, done: make(chan struct{}), release: release, slowStarted: make(chan struct{})}

	go func() {
		defer close(r.done)
		defer transport.CloseIdleConnections()
		// Retry until the host serves the address, as the real runner does.
		for ctx.Err() == nil {
			r.serve(ctx, client, token, secret)
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	DeferCleanup(r.stop)
	return r
}

func (r *fakeRunner) serve(ctx context.Context, client kvarnv1connect.BridgeServiceClient, token, secret string) {
	stream, err := client.Register(ctx, &v1.RegisterRequest{Token: token, ReconnectSecret: secret})
	if err != nil {
		return
	}
	defer stream.Close()
	for {
		cmd, err := stream.Receive()
		if err != nil {
			return
		}
		if cmd.GetHeartbeat() != nil {
			continue
		}
		go func() {
			result := &v1.CommandResult{CommandId: cmd.CommandId, Token: token}
			switch c := cmd.Command.(type) {
			case *v1.RunnerCommand_Exec:
				if c.Exec.Command == "slow" && r.release != nil {
					r.slowOnce.Do(func() { close(r.slowStarted) })
					select {
					case <-r.release:
					case <-ctx.Done():
						return
					}
				}
				result.Result = &v1.CommandResult_Exec{Exec: &v1.ExecResponse{Stdout: "ran " + c.Exec.Command}}
			case *v1.RunnerCommand_SetClock:
				r.mu.Lock()
				r.clock = time.Unix(0, c.SetClock.UnixNano)
				r.mu.Unlock()
				result.Result = &v1.CommandResult_SetClock{SetClock: &v1.SetClockResponse{}}
			default:
				result.Error = "unsupported by the fake runner"
			}
			client.ReportResult(ctx, result)
		}()
	}
}

func (r *fakeRunner) stop() {
	r.cancel()
	<-r.done
}

func (r *fakeRunner) clockSet() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clock
}

// cuttableListener closes every connection it accepted when cut, so a test
// can end the host side of a bridge the way a destroyed VM does.
type cuttableListener struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *cuttableListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.conns = append(l.conns, c)
	l.mu.Unlock()
	return c, nil
}

func (l *cuttableListener) cut() {
	l.Listener.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		c.Close()
	}
}

func newListener() *cuttableListener {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	return &cuttableListener{Listener: ln}
}

var _ = Describe("Session suspend and resume", func() {
	const (
		token  = "suspend-token"
		secret = "runner-secret"
	)

	var (
		registry *dispatch.Registry
		handler  *dispatch.Handler
		provider *bootProvider
		first    *cuttableListener
		runner   *fakeRunner
		sess     *sandbox.Session
		ctx      context.Context
	)

	exec := func(command string) (string, error) {
		resp, err := sess.BareProxy().Exec(ctx, &v1.ExecRequest{Command: command})
		if err != nil {
			return "", err
		}
		return resp.Stdout, nil
	}

	// execAsync runs exec on its own goroutine and returns where its error
	// arrives.
	execAsync := func(command string) <-chan error {
		errCh := make(chan error, 1)
		go func() {
			_, err := exec(command)
			errCh <- err
		}()
		return errCh
	}

	BeforeEach(func() {
		ctx = context.Background()
		DeferCleanup(sandbox.SetRunnerReconnectTimeoutForTest(5 * time.Second))

		registry = dispatch.NewRegistry()
		handler = dispatch.NewHandler(registry, dispatch.WithHeartbeatInterval(50*time.Millisecond))
		provider = &bootProvider{registry: registry}
		_, err := registry.Register(token)
		Expect(err).NotTo(HaveOccurred())

		first = newListener()
		sess, err = sandbox.NewBridgedSessionForTest(provider, &vm.VM{ID: "vm-before"}, first, registry, handler, token)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(sess.Close)

		runner = startFakeRunner(first.Addr().String(), token, secret, nil)
		Expect(exec("ready")).To(Equal("ran ready"))
	})

	// suspend stands in for the provider: the VM goes away, and with it the
	// runner's connection.
	suspend := func() {
		runner.stop()
		first.cut()
	}

	It("holds commands while suspended and runs them after the resume", func() {
		state, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(state.Token).To(Equal(token))
		Expect(state.ReconnectVerifier).To(HaveLen(32))
		Expect(state.ShellSessionID).To(Equal("shell-1"))

		pending := execAsync("during")
		suspend()
		// The disconnect is expected, so the command waits rather than fail.
		Consistently(pending, "300ms").ShouldNot(Receive())

		second := newListener()
		DeferCleanup(second.cut)
		resumed := make(chan error, 1)
		go func() {
			resumed <- sess.AfterResume(ctx, &vm.VM{ID: "vm-after"}, &vm.RunnerConn{Listener: second})
		}()
		restored := startFakeRunner(second.Addr().String(), token, secret, nil)

		Eventually(resumed, "5s").Should(Receive(BeNil()))
		Expect(restored.clockSet()).To(BeTemporally("~", time.Now(), 5*time.Second))
		Eventually(pending, "5s").Should(Receive(BeNil()))
		Expect(exec("after")).To(Equal("ran after"))
		Expect(sess.VM().ID).To(Equal("vm-after"))

		// Closing the session destroys the VM that runs now.
		sess.Close()
		Expect(provider.Destroyed()).To(Equal([]string{"vm-after"}))
	})

	It("refuses a runner without the secret and fails the commands that waited", func() {
		DeferCleanup(sandbox.SetRunnerReconnectTimeoutForTest(500 * time.Millisecond))
		_, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		pending := execAsync("during")
		suspend()

		second := newListener()
		DeferCleanup(second.cut)
		startFakeRunner(second.Addr().String(), token, "guessed", nil)

		err = sess.AfterResume(ctx, &vm.VM{ID: "vm-after"}, &vm.RunnerConn{Listener: second})
		Expect(err).To(HaveOccurred())

		Eventually(pending, "2s").Should(Receive(MatchError(sandbox.ErrRunnerDisconnected)))
		_, err = exec("later")
		Expect(err).To(MatchError(sandbox.ErrRunnerDisconnected))
	})

	It("waits for a command in flight before it lets the VM be suspended", func() {
		release := make(chan struct{})
		runner.stop()
		runner = startFakeRunner(first.Addr().String(), token, secret, release)
		Eventually(func() error { _, err := exec("ready"); return err }, "5s").Should(Succeed())

		slow := execAsync("slow")
		Eventually(runner.slowStarted, "5s").Should(BeClosed())

		short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, err := sess.PrepareSuspend(short)
		Expect(err).To(MatchError(context.DeadlineExceeded))
		// A suspend that gave up opens the gate again.
		Expect(exec("between")).To(Equal("ran between"))

		prepared := make(chan error, 1)
		go func() {
			_, err := sess.PrepareSuspend(ctx)
			prepared <- err
		}()
		Consistently(prepared, "200ms").ShouldNot(Receive())
		close(release)
		Eventually(slow, "5s").Should(Receive(BeNil()))
		Eventually(prepared, "5s").Should(Receive(BeNil()))
		sess.CancelSuspend()
	})

	It("lets held commands go on when the suspend is cancelled", func() {
		_, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		pending := execAsync("held")
		Consistently(pending, "200ms").ShouldNot(Receive())

		sess.CancelSuspend()
		Eventually(pending, "5s").Should(Receive(BeNil()))
	})

	It("still reports a runner that vanished without a suspend at once", func() {
		_, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		sess.CancelSuspend()

		runner.stop()
		first.cut()
		started := time.Now()
		_, err = exec("after-death")
		Expect(err).To(MatchError(sandbox.ErrRunnerDisconnected))
		Expect(time.Since(started)).To(BeNumerically("<", time.Second))
	})

	It("refuses to suspend when the runner is not attached", func() {
		runner.stop()
		first.cut()
		Eventually(func() error { _, err := exec("probe"); return err }, "5s").
			Should(MatchError(sandbox.ErrRunnerDisconnected))

		_, err := sess.PrepareSuspend(ctx)
		Expect(err).To(MatchError(sandbox.ErrRunnerDisconnected))
	})

	It("does not wait for the resume when the session is closed while suspended", func() {
		_, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		pending := execAsync("held")
		suspend()

		sess.Close()
		Eventually(pending, "2s").Should(Receive(MatchError(sandbox.ErrRunnerDisconnected)))
	})

	It("does not destroy a VM the provider already destroyed in the suspend", func() {
		_, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		suspend()
		sess.VMGone()
		Expect(sess.VM()).To(BeNil())

		sess.Close()
		Expect(provider.Destroyed()).To(BeEmpty())
	})

	It("is taken over by a new process through Reattach", func() {
		state, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		suspend()

		// The new process has its own registry and knows only the state.
		newRegistry := dispatch.NewRegistry()
		newHandler := dispatch.NewHandler(newRegistry, dispatch.WithHeartbeatInterval(50*time.Millisecond))
		second := newListener()
		DeferCleanup(second.cut)
		restored := startFakeRunner(second.Addr().String(), token, secret, nil)

		reattached, err := sandbox.Reattach(ctx, sandbox.ReattachOpts{
			Provider:      provider,
			Instance:      &vm.VM{ID: "vm-reattached"},
			Conn:          &vm.RunnerConn{Listener: second},
			State:         *state,
			Registry:      newRegistry,
			BridgeHandler: newHandler,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(reattached.Close)

		Expect(restored.clockSet()).To(BeTemporally("~", time.Now(), 5*time.Second))
		Expect(reattached.ShellSessionID).To(Equal("shell-1"))
		Expect(reattached.WorkingDir).To(Equal(state.WorkingDir))
		resp, err := reattached.BareProxy().Exec(ctx, &v1.ExecRequest{Command: "again"})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Stdout).To(Equal("ran again"))
		Expect(reattached.VM().ID).To(Equal("vm-reattached"))
	})

	It("fails Reattach when the runner does not come back", func() {
		DeferCleanup(sandbox.SetRunnerReconnectTimeoutForTest(300 * time.Millisecond))
		state, err := sess.PrepareSuspend(ctx)
		Expect(err).NotTo(HaveOccurred())
		suspend()

		newRegistry := dispatch.NewRegistry()
		second := newListener()
		DeferCleanup(second.cut)
		_, err = sandbox.Reattach(ctx, sandbox.ReattachOpts{
			Provider:      provider,
			Instance:      &vm.VM{ID: "vm-reattached"},
			Conn:          &vm.RunnerConn{Listener: second},
			State:         *state,
			Registry:      newRegistry,
			BridgeHandler: dispatch.NewHandler(newRegistry),
		})
		Expect(err).To(HaveOccurred())
		// The failed attempt released what it took.
		_, ok := newRegistry.Lookup(token)
		Expect(ok).To(BeFalse())
		Expect(provider.Destroyed()).To(ContainElement("vm-reattached"))
	})
})

var _ = Describe("ResumeState", func() {
	It("is rejected by Reattach without a listener", func() {
		_, err := sandbox.Reattach(context.Background(), sandbox.ReattachOpts{
			Provider: &bootProvider{},
			Instance: &vm.VM{ID: "x"},
		})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, sandbox.ErrRunnerDisconnected)).To(BeFalse())
		Expect(fmt.Sprint(err)).To(ContainSubstring("listener"))
	})
})
