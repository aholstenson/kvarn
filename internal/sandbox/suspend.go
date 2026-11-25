package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/dispatch"
	"github.com/aholstenson/kvarn/internal/vm"
)

// runnerReconnectTimeout is how long a resumed VM's runner has to register
// again before the resume counts as failed. The runner starts to dial as soon
// as the restored guest notices its vsock connections were reset, so it is
// usually back within a second. A runner that is not back after this long is
// not coming back, and the caller falls back to booting a fresh VM.
var runnerReconnectTimeout = 60 * time.Second

// ResumeState is what a later orchestrator process needs to take over a
// session whose VM was suspended, given to Reattach. It holds the bridge token,
// which authenticates the runner's RPCs, so keep it as private as the VM
// snapshot it belongs to (0600, next to the snapshot). It does not hold the
// runner's reconnect secret, only a digest that can check it.
type ResumeState struct {
	Token             string `json:"token"`
	ReconnectVerifier []byte `json:"reconnect_verifier"`
	// PeerCID is the vsock CID the runner connected from, or 0 when the
	// transport does not expose one. A resumed VM keeps its CID.
	PeerCID        uint32 `json:"peer_cid,omitempty"`
	ShellSessionID string `json:"shell_session_id"`
	WorkingDir     string `json:"working_dir"`
	BaseCommit     string `json:"base_commit,omitempty"`
	Preview        bool   `json:"preview,omitempty"`
}

// VM returns the VM the session runs on now. It changes when AfterResume
// installs a resumed VM.
func (s *Session) VM() *vm.VM {
	if s.link == nil {
		return nil
	}
	instance, _ := s.link.current()
	return instance
}

// PrepareSuspend readies the session for its VM to be suspended. It stops new
// commands, which from now on wait until AfterResume, waits until the commands
// in flight are done (bounded by ctx), and checks that the runner can register
// again after a restore. The disconnect that the suspend causes is then
// expected and does not fail commands as a dead runner would.
//
// After a nil error, the caller suspends the VM and then calls exactly one of
// AfterResume (the VM is back), CancelSuspend (the VM was not suspended after
// all and still runs) or Close (the session is given up). The returned state
// is what Reattach needs if this process does not live to resume the VM.
func (s *Session) PrepareSuspend(ctx context.Context) (*ResumeState, error) {
	if s.bareProxy == nil || s.runner == nil || s.link == nil {
		return nil, errors.New("session has no runner bridge to suspend")
	}
	if err := s.bareProxy.hold(ctx); err != nil {
		return nil, err
	}

	// A runner that is not attached now may have given up already, and a
	// snapshot of it would resume into nothing. The VM is better served by
	// the caller's fallback.
	if !s.runner.IsConnected() {
		s.bareProxy.release()
		return nil, fmt.Errorf("prepare suspend: %w", ErrRunnerDisconnected)
	}
	verifier := s.runner.ReconnectVerifier()
	if verifier == nil {
		s.bareProxy.release()
		return nil, errors.New("prepare suspend: the runner registered without a reconnect secret, so it cannot come back after a restore")
	}

	_, listener := s.link.current()
	cid, _ := dispatch.ListenerPeerCID(listener)
	return &ResumeState{
		Token:             s.token,
		ReconnectVerifier: verifier,
		PeerCID:           cid,
		ShellSessionID:    s.ShellSessionID,
		WorkingDir:        s.WorkingDir,
		BaseCommit:        s.BaseCommit,
		Preview:           s.preview,
	}, nil
}

// VMGone tells the session that the provider destroyed its VM while it saved
// it to a snapshot. Close then does not try to destroy that VM again, and
// AfterResume can still bring the session back on the resumed VM.
func (s *Session) VMGone() {
	if s.link != nil {
		s.link.forget()
	}
}

// CancelSuspend undoes PrepareSuspend when the VM was not suspended and still
// runs. The commands that waited go on, and a disconnect is again reported at
// once.
func (s *Session) CancelSuspend() {
	if s.bareProxy != nil {
		s.bareProxy.release()
	}
}

// AfterResume connects the session to its VM after a restore from a memory
// snapshot. instance and conn are what the provider's resume returned. It
// serves the bridge on the new listener, waits for the runner to register
// again (bounded by ctx and runnerReconnectTimeout), sets the guest's clock
// from the host's, and then lets commands through again.
//
// The shell session and the processes in the guest survive, because the
// runner process does. Guest TCP connections that were open at suspend do
// not.
//
// When it fails, every command waiting and every later one fails with
// ErrRunnerDisconnected, and the caller closes the session and falls back to
// booting a fresh VM.
func (s *Session) AfterResume(ctx context.Context, instance *vm.VM, conn *vm.RunnerConn) error {
	if s.bareProxy == nil || s.runner == nil || s.link == nil {
		return errors.New("session has no runner bridge to resume")
	}
	if err := s.reconnect(ctx, instance, conn); err != nil {
		s.bareProxy.fail(fmt.Errorf("%w: VM did not resume: %v", ErrRunnerDisconnected, err))
		return err
	}
	s.bareProxy.release()
	return nil
}

func (s *Session) reconnect(ctx context.Context, instance *vm.VM, conn *vm.RunnerConn) error {
	if instance == nil {
		return errors.New("resume: no VM")
	}
	if conn == nil || conn.Listener == nil {
		return errors.New("resume: provider did not supply a runner listener; bridge cannot be served safely")
	}

	_, old := s.link.current()
	expected := conn.ExpectedPeerCID
	if expected == 0 {
		if cid, ok := dispatch.ListenerPeerCID(old); ok {
			expected = cid
		}
	}
	listener := dispatch.WrapListener(conn.Listener, expected)
	go dispatch.Serve(listener, s.handler)
	if prev := s.link.replace(instance, listener); prev != nil {
		prev.Close()
	}

	return waitForRunner(ctx, s.runner, s.bareProxy)
}

// waitForRunner waits for a resumed runner to register again and then sets
// the guest's clock. The clock comes first, before any other command: it
// stood still while the VM was suspended, and a guest clock that is more than
// an hour behind rejects the TLS certificates the egress proxy issues, which
// are valid from one hour before the host's time.
func waitForRunner(ctx context.Context, pr *dispatch.PendingRunner, proxy *BridgeProxy) error {
	waitCtx, cancel := context.WithTimeout(ctx, runnerReconnectTimeout)
	defer cancel()
	if err := pr.WaitConnected(waitCtx); err != nil {
		return fmt.Errorf("wait for runner to register again: %w", err)
	}
	if err := proxy.setClock(waitCtx, time.Now()); err != nil {
		return fmt.Errorf("set guest clock: %w", err)
	}
	return nil
}

// ReattachOpts configures Reattach.
type ReattachOpts struct {
	Provider vm.Provider
	// Instance and Conn are what the provider's resume returned.
	Instance *vm.VM
	Conn     *vm.RunnerConn
	// State is what PrepareSuspend returned in the process that suspended
	// the VM.
	State ResumeState

	// Registry and BridgeHandler share dispatch infrastructure with the
	// caller, as in Opts. When nil, the session creates its own.
	Registry      *dispatch.Registry
	BridgeHandler *dispatch.Handler
}

// Reattach builds a Session around a VM that an earlier orchestrator process
// suspended. It restores the runner's registration from the state, serves the
// bridge, waits for the runner to register again and sets the guest clock, as
// AfterResume does. The session it returns runs commands like one from Start,
// in the same shell session as before.
//
// It does not restore the cache layers, so SaveCache on the session does
// nothing.
func Reattach(ctx context.Context, opts ReattachOpts) (_ *Session, retErr error) {
	if opts.Provider == nil || opts.Instance == nil {
		return nil, errors.New("reattach: provider and VM are required")
	}
	if opts.Conn == nil || opts.Conn.Listener == nil {
		return nil, errors.New("reattach: provider did not supply a runner listener; bridge cannot be served safely")
	}

	registry, handler := opts.Registry, opts.BridgeHandler
	if registry == nil {
		registry = dispatch.NewRegistry()
		handler = dispatch.NewHandler(registry)
	}

	sess := &Session{
		ShellSessionID: opts.State.ShellSessionID,
		WorkingDir:     opts.State.WorkingDir,
		BaseCommit:     opts.State.BaseCommit,
		preview:        opts.State.Preview,
		token:          opts.State.Token,
		registry:       registry,
		handler:        handler,
	}
	defer func() {
		if retErr != nil {
			sess.Close()
		}
	}()

	pr, err := registry.Restore(opts.State.Token, opts.State.ReconnectVerifier)
	if err != nil {
		return nil, fmt.Errorf("reattach: restore runner registration: %w", err)
	}
	sess.runner = pr
	sess.addCloser(func() { registry.Remove(opts.State.Token) })

	link := &vmLink{provider: opts.Provider}
	sess.link = link
	sess.addCloser(link.destroy)
	if opts.Instance.DialGuest != nil {
		sess.dialGuest = link.dialGuest
	}

	expected := opts.Conn.ExpectedPeerCID
	if expected == 0 {
		expected = opts.State.PeerCID
	}
	listener := dispatch.WrapListener(opts.Conn.Listener, expected)
	go dispatch.Serve(listener, handler)
	link.replace(opts.Instance, listener)
	sess.addCloser(link.closeListener)

	proxy := NewBridgeProxy(pr.CommandCh, pr.ResultCh, pr.OutputCh, pr)
	sess.bareProxy = proxy
	sess.Runner = proxy

	if err := waitForRunner(ctx, pr, proxy); err != nil {
		return nil, fmt.Errorf("reattach: %w", err)
	}
	sess.VmInfo = pr.VmInfo

	if sess.ShellSessionID != "" {
		shellID := sess.ShellSessionID
		sess.addCloser(func() {
			closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if _, err := proxy.CloseSession(closeCtx, &v1.CloseSessionRequest{SessionId: shellID}); err != nil {
				slog.Debug("failed to close shell session", "error", err)
			}
		})
	}
	return sess, nil
}
