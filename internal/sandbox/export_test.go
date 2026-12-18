package sandbox

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/aholstenson/kvarn/internal/dispatch"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/vm"
)

// PinNixpkgsRevsForTest exposes the channel-to-commit rewrite Start applies to
// resolved dependencies.
func PinNixpkgsRevsForTest(ctx context.Context, deps []project.ResolvedDep, revOf NixpkgsRevFunc) []project.ResolvedDep {
	return pinNixpkgsRevs(ctx, deps, revOf)
}

// SetDependencyRetryBackoffForTest replaces the dependency install retry
// schedule so specs can exercise the retry path without waiting out the real
// backoff. It returns a function that restores the previous schedule.
func SetDependencyRetryBackoffForTest(waits []time.Duration) func() {
	prev := dependencyRetryBackoff
	dependencyRetryBackoff = waits
	return func() { dependencyRetryBackoff = prev }
}

// NewTestSession returns an empty Session for use in unit tests.
func NewTestSession() *Session {
	return &Session{}
}

// AddCloserForTest registers a closer function on the session, mirroring the
// internal addCloser method so tests can exercise Close() without a real VM.
func (s *Session) AddCloserForTest(fn func()) {
	s.addCloser(fn)
}

// SetBootRetryForTest replaces the boot retry schedule and the runner
// registration timeout so specs can exercise boot retries without waiting out
// the real values. It returns a function that restores the previous values.
func SetBootRetryForTest(waits []time.Duration, registerTimeout time.Duration) func() {
	prevWaits, prevTimeout := bootRetryBackoff, runnerRegisterTimeout
	bootRetryBackoff, runnerRegisterTimeout = waits, registerTimeout
	return func() { bootRetryBackoff, runnerRegisterTimeout = prevWaits, prevTimeout }
}

// BootVMForTest runs the boot step of Start, retries included, against
// opts.Provider. It returns the ID of the VM that booted and a function that
// releases everything the boot acquired.
func BootVMForTest(ctx context.Context, opts Opts, registry *dispatch.Registry) (string, func(), error) {
	b, err := bootVM(ctx, opts, opts.CreateOpts, registry, dispatch.NewHandler(registry))
	if err != nil {
		return "", nil, err
	}
	return b.instance.ID, b.release, nil
}

// SetRunnerReconnectTimeoutForTest replaces how long a resume waits for the
// runner. It returns a function that restores the previous value.
func SetRunnerReconnectTimeoutForTest(d time.Duration) func() {
	prev := runnerReconnectTimeout
	runnerReconnectTimeout = d
	return func() { runnerReconnectTimeout = prev }
}

// NewBridgedSessionForTest builds a Session whose bridge is served on
// listener the way Start serves it after the boot, with none of the rest of
// Start. The token must already be registered in registry.
func NewBridgedSessionForTest(provider vm.Provider, instance *vm.VM, listener net.Listener, registry *dispatch.Registry, handler *dispatch.Handler, token string) (*Session, error) {
	pr, ok := registry.Lookup(token)
	if !ok {
		return nil, errors.New("token is not registered")
	}
	link := &vmLink{provider: provider}
	wrapped := dispatch.WrapListener(listener, 0)
	go dispatch.Serve(wrapped, handler)
	link.replace(instance, wrapped)

	proxy := NewBridgeProxy(pr.CommandCh, pr.ResultCh, pr.OutputCh, pr)
	sess := &Session{
		Runner:         proxy,
		ShellSessionID: "shell-1",
		WorkingDir:     "/home/kvarn/workspace",
		bareProxy:      proxy,
		token:          token,
		registry:       registry,
		handler:        handler,
		runner:         pr,
		link:           link,
	}
	sess.addCloser(func() { registry.Remove(token) })
	sess.addCloser(link.destroy)
	sess.addCloser(link.closeListener)
	return sess, nil
}

// SetGitTransferForTest replaces the directory that holds the git transfer
// directories and the user that the agent's commands run as, so specs can
// run the transfers without root. It returns a function that restores both.
func SetGitTransferForTest(root, user string) func() {
	prevRoot, prevUser := gitTransferRoot, gitTransferUser
	gitTransferRoot, gitTransferUser = root, user
	return func() { gitTransferRoot, gitTransferUser = prevRoot, prevUser }
}
