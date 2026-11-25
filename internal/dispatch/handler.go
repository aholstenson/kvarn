package dispatch

import (
	"context"
	"io"
	"time"

	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
)

const streamChunkSize = 512 * 1024 // 512KB

// connChunkSize bounds one message of a proxied connection. It is far smaller
// than a file chunk on purpose: this carries a browser's traffic, where a
// message is whatever has arrived so far, and a large buffer only costs memory
// per open connection.
const connChunkSize = 32 * 1024

// DefaultHeartbeatInterval is how often the host sends a heartbeat on an
// idle Register stream. The runner treats a stream as lost when nothing has
// arrived for several intervals, so this also sets how long a runner takes to
// notice a stream that died without an error.
const DefaultHeartbeatInterval = 15 * time.Second

// Handler implements kvarnv1connect.BridgeServiceHandler by dispatching
// Register and ReportResult calls through a Registry.
type Handler struct {
	kvarnv1connect.UnimplementedBridgeServiceHandler
	registry          *Registry
	heartbeatInterval time.Duration
}

// HandlerOption configures a Handler.
type HandlerOption func(*Handler)

// WithHeartbeatInterval replaces DefaultHeartbeatInterval.
func WithHeartbeatInterval(d time.Duration) HandlerOption {
	return func(h *Handler) { h.heartbeatInterval = d }
}

// NewHandler creates a Handler backed by the given registry.
func NewHandler(registry *Registry, opts ...HandlerOption) *Handler {
	h := &Handler{registry: registry, heartbeatInterval: DefaultHeartbeatInterval}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// peerCIDFromContext returns the vsock CID of the request's underlying
// connection, if Serve was used to stand up the server and the transport is a
// vsock listener we recognise. A second return of false means the binding
// check is unenforceable and the caller should fall back to token-only auth.
func peerCIDFromContext(ctx context.Context) (uint32, bool) {
	conn, ok := ConnFromContext(ctx)
	if !ok {
		return 0, false
	}
	return PeerCIDFromConn(conn)
}

// checkPeerBinding verifies that the request comes from the same peer that
// owns the token, as recorded at Register time. Returns nil if either side's
// CID is unknown (token-only auth) or if the CIDs match; otherwise returns a
// PermissionDenied error.
func checkPeerBinding(ctx context.Context, pr *PendingRunner) error {
	expected := pr.ExpectedCID.Load()
	if expected == 0 {
		// No CID was captured at Register time (Register not yet completed,
		// or peer CID unavailable on this transport). Token-only auth.
		return nil
	}
	cid, ok := peerCIDFromContext(ctx)
	if !ok {
		// Transport doesn't expose a peer CID; nothing we can compare against.
		return nil
	}
	if cid != expected {
		return connect.Errorf(connect.CodePermissionDenied, "peer CID %d does not own this token", cid)
	}
	return nil
}

// Register implements BridgeServiceHandler. The runner calls this to receive
// commands. It calls it again with the same token and its reconnect secret
// when the stream breaks, and the new stream serves the same PendingRunner.
func (h *Handler) Register(ctx context.Context, req *v1.RegisterRequest, stream kvarnv1connect.BridgeServiceRegisterServerStream) error {
	pr, ok := h.registry.Lookup(req.Token)
	if !ok {
		return connect.NewError(connect.CodeNotFound, "unknown token")
	}

	// Only one Register stream owns the token at a time. Attaching arms the
	// disconnect signal and detaching fires it: this stream is the only thing
	// that drains CommandCh, so a caller whose command can no longer be
	// delivered fails at once rather than waiting out a deadline meant for a
	// runner that is still answering. Attaching also binds the token to the
	// peer's vsock CID for the life of the stream, so unary RPCs on the same
	// token are rejected if they come from a different peer.
	cid, haveCID := peerCIDFromContext(ctx)
	streamCtx, detach, err := pr.attach(ctx, req.ReconnectSecret, cid, haveCID)
	if err != nil {
		return err
	}
	defer detach()

	// Store VM info from the runner.
	pr.VmInfo = req.VmInfo

	// The first message goes out at once. It is how the runner learns that
	// the host accepted it: an RPC error surfaces only when the runner reads
	// the stream, so without a message a refused runner and an accepted one
	// that has no work look the same.
	if err := stream.Send(&v1.RunnerCommand{Command: &v1.RunnerCommand_Heartbeat{Heartbeat: &v1.Heartbeat{}}}); err != nil {
		return err
	}

	// Signal that the runner is connected.
	pr.MarkReady()

	ticker := time.NewTicker(h.heartbeatInterval)
	defer ticker.Stop()

	// Stream commands to the runner until the stream ends or is taken over.
	for {
		select {
		case cmd := <-pr.CommandCh:
			if err := stream.Send(cmd); err != nil {
				return err
			}
		case <-ticker.C:
			if err := stream.Send(&v1.RunnerCommand{Command: &v1.RunnerCommand_Heartbeat{Heartbeat: &v1.Heartbeat{}}}); err != nil {
				return err
			}
		case <-streamCtx.Done():
			return streamCtx.Err()
		}
	}
}

// ReportResult implements BridgeServiceHandler. The runner calls this to return results.
func (h *Handler) ReportResult(ctx context.Context, req *v1.CommandResult) (*v1.ReportResultResponse, error) {
	token := req.Token
	pr, ok := h.registry.Lookup(token)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return nil, err
	}

	pr.ResultCh <- req

	return &v1.ReportResultResponse{}, nil
}

// ReportOutput implements BridgeServiceHandler. The runner calls this to stream output chunks.
func (h *Handler) ReportOutput(ctx context.Context, req *v1.OutputChunk) (*v1.ReportOutputResponse, error) {
	token := req.Token
	pr, ok := h.registry.Lookup(token)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return nil, err
	}

	// Non-blocking send to avoid blocking the runner on slow consumers.
	select {
	case pr.OutputCh <- req:
	default:
	}

	return &v1.ReportOutputResponse{}, nil
}

// ReportProcessEvent implements BridgeServiceHandler. The runner calls this
// when a long-lived process exits.
//
// Unlike an output chunk, an exit cannot be dropped under load: it is the only
// notice the orchestrator gets that a service is gone, and a preview whose
// server died silently would keep answering requests with connection refused.
// The channel is buffered and a blocked send is bounded by the request context.
func (h *Handler) ReportProcessEvent(ctx context.Context, req *v1.ProcessEvent) (*v1.ReportProcessEventResponse, error) {
	pr, ok := h.registry.Lookup(req.Token)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return nil, err
	}

	select {
	case pr.ProcessEventCh <- req:
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeDeadlineExceeded, ctx.Err().Error())
	}

	return &v1.ReportProcessEventResponse{}, nil
}

// DownloadFile implements BridgeServiceHandler. The runner calls this to
// download a file from the orchestrator as a server-streamed sequence of chunks.
func (h *Handler) DownloadFile(ctx context.Context, req *v1.DownloadFileRequest, stream kvarnv1connect.BridgeServiceDownloadFileServerStream) error {
	pr, ok := h.registry.Lookup(req.Token)
	if !ok {
		return connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return err
	}

	t, ok := pr.LookupTransfer(req.TransferId)
	if !ok {
		return connect.NewError(connect.CodeNotFound, "unknown transfer")
	}
	defer func() {
		t.Reader.Close()
		pr.RemoveTransfer(req.TransferId)
		close(t.Done)
	}()

	// Send metadata as the first chunk.
	if err := stream.Send(&v1.FileStreamChunk{
		Payload: &v1.FileStreamChunk_Start{Start: t.Meta},
	}); err != nil {
		return err
	}

	// Stream data in fixed-size chunks.
	buf := make([]byte, streamChunkSize)
	var total int64
	for {
		n, readErr := t.Reader.Read(buf)
		if n > 0 {
			total += int64(n)
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if err := stream.Send(&v1.FileStreamChunk{
				Payload: &v1.FileStreamChunk_Data{Data: chunk},
			}); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read transfer data: %w", readErr)
		}
	}

	return nil
}

// ReadConnection implements BridgeServiceHandler. The runner calls this once
// per proxied connection to receive what the client outside the VM sent. The
// stream ends when the client half-closes, which the runner turns into a
// half-close on the guest socket so a request/response protocol completes.
func (h *Handler) ReadConnection(ctx context.Context, req *v1.ReadConnectionRequest, stream kvarnv1connect.BridgeServiceReadConnectionServerStream) error {
	pr, ok := h.registry.Lookup(req.Token)
	if !ok {
		return connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return err
	}

	c, ok := pr.LookupConn(req.ConnectionId)
	if !ok {
		return connect.NewError(connect.CodeNotFound, "unknown connection")
	}
	defer c.Reader.Close()

	// Reads are forwarded as they arrive rather than filled to a buffer: this
	// carries interactive traffic, and holding a partial request back until
	// more of it turns up would stall every protocol that waits for an answer.
	buf := make([]byte, connChunkSize)
	for {
		n, readErr := c.Reader.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if err := stream.Send(&v1.ConnectionChunk{
				Payload: &v1.ConnectionChunk_Data{Data: chunk},
			}); err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			// The client going away is how a connection normally ends, not a
			// failure worth reporting to the runner.
			return nil
		}
	}
}

// WriteConnection implements BridgeServiceHandler. The runner calls this once
// per proxied connection to send back what the guest server answered.
func (h *Handler) WriteConnection(ctx context.Context, clientStream kvarnv1connect.BridgeServiceWriteConnectionServerStream) (*v1.WriteConnectionResult, error) {
	first, err := clientStream.Receive()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, connect.NewError(connect.CodeInvalidArgument, "empty stream")
		}
		return nil, err
	}

	start := first.GetStart()
	if start == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "first chunk must be start metadata")
	}

	pr, ok := h.registry.Lookup(start.Token)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return nil, err
	}

	c, ok := pr.LookupConn(start.ConnectionId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown connection")
	}
	// Closing the writer is what tells the client the guest is done answering.
	defer c.Writer.Close()

	var total int64
	for {
		msg, err := clientStream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		data := msg.GetData()
		if data == nil {
			continue
		}
		n, err := c.Writer.Write(data)
		if err != nil {
			return nil, fmt.Errorf("write connection data: %w", err)
		}
		total += int64(n)
	}

	return &v1.WriteConnectionResult{BytesWritten: total}, nil
}

// UploadFile implements BridgeServiceHandler. The runner calls this to
// upload a file to the orchestrator as a client-streamed sequence of chunks.
func (h *Handler) UploadFile(ctx context.Context, clientStream kvarnv1connect.BridgeServiceUploadFileServerStream) (*v1.FileStreamResult, error) {
	// First message must be the start metadata.
	first, err := clientStream.Receive()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, connect.NewError(connect.CodeInvalidArgument, "empty stream")
		}
		return nil, err
	}

	start := first.GetStart()
	if start == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "first chunk must be start metadata")
	}

	pr, ok := h.registry.Lookup(start.Token)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown token")
	}
	if err := checkPeerBinding(ctx, pr); err != nil {
		return nil, err
	}

	t, ok := pr.LookupTransfer(start.TransferId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "unknown transfer")
	}
	var writeErr error
	defer func() {
		pr.RemoveTransfer(start.TransferId)
		// Use CloseWithError if available (e.g. io.PipeWriter) to propagate
		// errors to the reader side; fall back to plain Close.
		if pwc, ok := t.Writer.(interface{ CloseWithError(error) error }); ok && writeErr != nil {
			pwc.CloseWithError(writeErr)
		} else {
			t.Writer.Close()
		}
		close(t.Done)
	}()

	// Receive data chunks and write to the transfer writer.
	var total int64
	for {
		msg, err := clientStream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			writeErr = err
			return nil, err
		}
		data := msg.GetData()
		if data == nil {
			continue
		}
		n, err := t.Writer.Write(data)
		if err != nil {
			writeErr = err
			return nil, fmt.Errorf("write transfer data: %w", err)
		}
		total += int64(n)
	}

	return &v1.FileStreamResult{
		BytesWritten: total,
	}, nil
}
