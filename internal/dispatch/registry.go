package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
)

// PendingTransfer tracks an in-flight file transfer between orchestrator and runner.
type PendingTransfer struct {
	Reader io.ReadCloser       // for downloads (orchestrator→runner)
	Writer io.WriteCloser      // for uploads (runner→orchestrator)
	Meta   *v1.FileStreamStart // metadata for the transfer
	Done   chan struct{}       // closed when the transfer completes
}

// PendingConn is one TCP connection the runner has been asked to open inside
// the guest and carry over the bridge. The two directions are independent
// streams, so both halves live here for as long as the connection does; the
// side that owns the connection removes it when it is finished with it, not
// whichever stream ends first.
type PendingConn struct {
	// Reader yields what the client outside the VM sent. The ReadConnection
	// stream drains it into the guest socket.
	Reader io.ReadCloser
	// Writer receives what the guest server answered. The WriteConnection
	// stream fills it.
	Writer io.WriteCloser
}

// PendingRunner holds the channels used to communicate with a runner that has
// registered with the bridge service.
//
// A PendingRunner outlives the Register streams that serve it. A runner whose
// stream breaks registers again with the reconnect secret it sent the first
// time, and the same PendingRunner, with the same channels, serves the new
// stream. That is what lets a holder of the channels keep using them across a
// VM memory-snapshot restore, which resets every vsock connection.
type PendingRunner struct {
	CommandCh chan *v1.RunnerCommand
	ResultCh  chan *v1.CommandResult
	OutputCh  chan *v1.OutputChunk
	// ProcessEventCh carries unsolicited notifications about long-lived
	// processes. They arrive on their own channel rather than on ResultCh
	// because no command is waiting for them: the command that started the
	// process was answered the moment it was running.
	ProcessEventCh chan *v1.ProcessEvent
	DoneCh         chan struct{}
	doneOnce       sync.Once
	VmInfo         *v1.VmInfo

	// ExpectedCID is the peer vsock CID that owns this token, recorded when a
	// Register stream attaches. Subsequent bridge RPCs that carry the same
	// token must come from the same CID — a second process inside the VM
	// that learned the token cannot impersonate the runner from a different
	// vsock socket. Zero means "no stream attached" or "peer CID was not
	// extractable from the connection" (e.g. macOS vz transport).
	ExpectedCID atomic.Uint32

	mu        sync.Mutex
	transfers map[string]*PendingTransfer
	conns     map[string]*PendingConn
	// disconnected is closed when the Register stream that owned this runner
	// returns, and stays closed until a new stream installs a fresh channel.
	// Leaving the closed channel in place is what makes a command issued after
	// the runner died fail as immediately as one that was already in flight.
	//
	// It is nil until the first Register. Nothing has been lost yet at that
	// point, and a nil channel never fires in a select, so a caller waiting
	// before the runner has ever attached waits on its own deadline as before.
	disconnected chan struct{}
	// connected is closed while a Register stream is attached, and replaced
	// with an open channel when that stream ends. It is the signal a caller
	// waits on for a runner to come back.
	connected chan struct{}
	// owner is the Register stream attached now, or nil.
	owner *streamOwner
	// reconnectHash is the SHA-256 of the runner's reconnect secret, recorded
	// at the first registration that carried one. Once it is set, a Register
	// must present the matching secret.
	reconnectHash []byte
}

// streamOwner is one attached Register stream.
type streamOwner struct {
	// cancel ends the stream. A runner that registers again with a valid
	// reconnect secret takes over from a stream the host still believes is
	// alive, because a host that missed the break would otherwise refuse the
	// runner until its side noticed.
	cancel context.CancelFunc
}

// MarkReady signals that the runner is connected. Safe to call multiple times.
func (pr *PendingRunner) MarkReady() {
	pr.doneOnce.Do(func() { close(pr.DoneCh) })
}

// MarkConnected arms the disconnect signal for a newly opened Register stream.
// Every send to CommandCh depends on that stream being read, so the stream
// opening is the moment there is something for callers to lose.
func (pr *PendingRunner) MarkConnected() {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.markConnectedLocked()
}

func (pr *PendingRunner) markConnectedLocked() {
	pr.disconnected = make(chan struct{})
	c := pr.connectedLocked()
	select {
	case <-c:
	default:
		close(c)
	}
}

// MarkDisconnected reports that the Register stream has ended. Nothing drains
// CommandCh once it has, so commands sent to it can never be answered and the
// callers waiting on them are told immediately instead of waiting out their
// own deadlines. Safe to call more than once.
func (pr *PendingRunner) MarkDisconnected() {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	pr.markDisconnectedLocked()
}

func (pr *PendingRunner) markDisconnectedLocked() {
	if pr.disconnected == nil {
		return
	}
	select {
	case <-pr.disconnected:
	default:
		close(pr.disconnected)
	}
	select {
	case <-pr.connectedLocked():
		pr.connected = make(chan struct{})
	default:
	}
}

// connectedLocked returns the connected channel, making it on first use so a
// PendingRunner built as a literal works too.
func (pr *PendingRunner) connectedLocked() chan struct{} {
	if pr.connected == nil {
		pr.connected = make(chan struct{})
	}
	return pr.connected
}

// Disconnected returns a channel closed while the runner has no Register
// stream, or nil if no stream has ever been opened.
//
// Callers capture it once, before they send: a command handed to a stream that
// later drops is lost even if a restarted runner takes the token afterwards, so
// the signal a caller waits on has to be the one belonging to the stream it
// sent on.
func (pr *PendingRunner) Disconnected() <-chan struct{} {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.disconnected
}

// Connected returns a channel that is closed while a Register stream is
// attached. Capture it once and wait on it: a channel taken while the runner
// is away is closed when the runner comes back.
func (pr *PendingRunner) Connected() <-chan struct{} {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return pr.connectedLocked()
}

// IsConnected reports whether a Register stream is attached now.
func (pr *PendingRunner) IsConnected() bool {
	select {
	case <-pr.Connected():
		return true
	default:
		return false
	}
}

// WaitConnected blocks until a Register stream is attached or ctx ends.
func (pr *PendingRunner) WaitConnected(ctx context.Context) error {
	select {
	case <-pr.Connected():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReconnectVerifier returns the SHA-256 of the runner's reconnect secret, or
// nil when no registration has carried one. The value lets the host check a
// secret but not present one, so it can be kept with a VM snapshot and given
// to Registry.Restore by a later orchestrator process.
func (pr *PendingRunner) ReconnectVerifier() []byte {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	return bytes.Clone(pr.reconnectHash)
}

// attach makes the calling Register stream the owner of this runner. It
// checks the reconnect secret, takes over from a stream that is still
// attached when the secret allows it, and returns a context that ends when
// the stream is taken over, plus the function that detaches the stream.
func (pr *PendingRunner) attach(ctx context.Context, secret string, peerCID uint32, havePeerCID bool) (context.Context, func(), error) {
	var sum []byte
	if secret != "" {
		h := sha256.Sum256([]byte(secret))
		sum = h[:]
	}

	pr.mu.Lock()
	defer pr.mu.Unlock()

	if pr.reconnectHash != nil && (sum == nil || subtle.ConstantTimeCompare(sum, pr.reconnectHash) != 1) {
		return nil, nil, connect.NewError(connect.CodePermissionDenied, "reconnect secret does not match")
	}
	if old := pr.owner; old != nil {
		// Only a runner that proved it holds the secret recorded for this
		// token may push out the stream that is attached. Without a recorded
		// secret the bootstrap token is all a caller has, and that must not be
		// enough to take over a live runner.
		if pr.reconnectHash == nil {
			return nil, nil, connect.NewError(connect.CodeAlreadyExists, "token already has an active runner")
		}
		// The old stream is detached here rather than when its handler
		// returns: a handler blocked writing to a connection that is dead
		// but not yet closed can take a long time to return, and the runner
		// must not wait for it.
		old.cancel()
		pr.detachLocked(old)
	}

	if pr.reconnectHash == nil && sum != nil {
		pr.reconnectHash = sum
	}
	// A stream that ended leaves behind any command a caller put in
	// CommandCh's buffer in the same instant. That caller saw the old
	// stream's disconnect signal and has given up, so the command must not
	// run on the new stream.
	if pr.disconnected != nil {
		pr.drainStaleCommandsLocked()
	}
	streamCtx, cancel := context.WithCancel(ctx)
	owner := &streamOwner{cancel: cancel}
	pr.owner = owner
	pr.markConnectedLocked()
	if havePeerCID {
		pr.ExpectedCID.Store(peerCID)
	}

	detach := func() {
		cancel()
		pr.mu.Lock()
		defer pr.mu.Unlock()
		pr.detachLocked(owner)
	}
	return streamCtx, detach, nil
}

// detachLocked releases the runner from owner, if owner still holds it. A
// stream that was taken over finds a new owner in place and changes nothing.
func (pr *PendingRunner) detachLocked(owner *streamOwner) {
	if pr.owner != owner {
		return
	}
	pr.owner = nil
	pr.ExpectedCID.Store(0)
	pr.markDisconnectedLocked()
}

// drainStaleCommandsLocked empties CommandCh without blocking.
func (pr *PendingRunner) drainStaleCommandsLocked() {
	for {
		select {
		case cmd := <-pr.CommandCh:
			slog.Warn("dropping command sent to a bridge stream that had ended", "command_id", cmd.GetCommandId())
		default:
			return
		}
	}
}

// RegisterTransfer registers a pending file transfer by ID.
func (pr *PendingRunner) RegisterTransfer(id string, t *PendingTransfer) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.transfers == nil {
		pr.transfers = make(map[string]*PendingTransfer)
	}
	pr.transfers[id] = t
}

// LookupTransfer returns the PendingTransfer for the given ID, if any.
func (pr *PendingRunner) LookupTransfer(id string) (*PendingTransfer, bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	t, ok := pr.transfers[id]
	return t, ok
}

// RemoveTransfer deletes a pending transfer by ID.
func (pr *PendingRunner) RemoveTransfer(id string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	delete(pr.transfers, id)
}

// RegisterConn registers a proxied connection by ID, before the command that
// asks the runner to dial is sent: the runner opens its streams as soon as the
// connection is up, which can be before the command's own result gets back.
func (pr *PendingRunner) RegisterConn(id string, c *PendingConn) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.conns == nil {
		pr.conns = make(map[string]*PendingConn)
	}
	pr.conns[id] = c
}

// LookupConn returns the PendingConn for the given ID, if any.
func (pr *PendingRunner) LookupConn(id string) (*PendingConn, bool) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	c, ok := pr.conns[id]
	return c, ok
}

// RemoveConn deletes a proxied connection by ID.
func (pr *PendingRunner) RemoveConn(id string) {
	pr.mu.Lock()
	defer pr.mu.Unlock()
	delete(pr.conns, id)
}

// Registry tracks pending runners by their bootstrap token.
type Registry struct {
	mu      sync.Mutex
	pending map[string]*PendingRunner
}

// NewRegistry creates a new empty Registry.
func NewRegistry() *Registry {
	return &Registry{
		pending: make(map[string]*PendingRunner),
	}
}

// Register creates a PendingRunner for the given token.
// Returns an error if the token is already registered.
func (r *Registry) Register(token string) (*PendingRunner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.pending[token]; exists {
		return nil, errors.New("token already registered")
	}

	pr := newPendingRunner()
	r.pending[token] = pr
	return pr, nil
}

// Restore creates a PendingRunner for a token whose runner registered with an
// earlier orchestrator process, such as one in a VM restored from a memory
// snapshot. verifier is what PendingRunner.ReconnectVerifier returned there.
// Only a runner that presents the matching reconnect secret can register.
func (r *Registry) Restore(token string, verifier []byte) (*PendingRunner, error) {
	if len(verifier) != sha256.Size {
		return nil, errors.New("reconnect verifier must be a SHA-256 digest")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.pending[token]; exists {
		return nil, errors.New("token already registered")
	}
	pr := newPendingRunner()
	pr.reconnectHash = bytes.Clone(verifier)
	r.pending[token] = pr
	return pr, nil
}

func newPendingRunner() *PendingRunner {
	return &PendingRunner{
		CommandCh:      make(chan *v1.RunnerCommand, 1),
		ResultCh:       make(chan *v1.CommandResult, 1),
		OutputCh:       make(chan *v1.OutputChunk, 64),
		ProcessEventCh: make(chan *v1.ProcessEvent, 16),
		DoneCh:         make(chan struct{}),
		connected:      make(chan struct{}),
	}
}

// Lookup returns the PendingRunner for the given token, if any.
func (r *Registry) Lookup(token string) (*PendingRunner, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pr, ok := r.pending[token]
	return pr, ok
}

// Remove deletes the PendingRunner for the given token.
func (r *Registry) Remove(token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.pending, token)
}
