package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
)

const streamChunkSize = 512 * 1024 // 512KB

// maxConcurrentCommands bounds how many commands the runner works on at once.
// The ceiling exists so a caller cannot make the guest spawn work without
// limit; it is set well above the number of tools an agent turn issues in
// parallel, so reaching it means something upstream is misbehaving rather than
// a busy job hitting a wall. Once it is reached the receive loop stops reading
// the stream, which is the backpressure the orchestrator should feel.
const maxConcurrentCommands = 32

// bridgeTimings holds the registration and reconnection limits. Tests pass
// shorter ones; the runner uses defaultBridgeTimings.
type bridgeTimings struct {
	// firstRegisterAttempts and firstRegisterDelay bound the first
	// registration. The vsock modules or the bridge server may not be ready
	// at once after boot, but the host gives a new VM only a short time to
	// register before it boots another, so there is no point in a long wait.
	firstRegisterAttempts int
	firstRegisterDelay    time.Duration

	// reconnectAttempts bounds how often the runner tries to register again
	// after an established stream broke. The bound is a count of attempts and
	// not a time on the guest's clocks: the wall clock stands still while the
	// VM is suspended and is wrong after a restore, and whether the monotonic
	// clock includes the suspended time depends on the hypervisor. The loop
	// does not run while the VM is suspended, so a count measures only time
	// the guest actually runs, however long the suspension. With the default
	// backoff, the attempts cover about 15 minutes of running time, which is
	// far more than the host needs to serve a resumed VM. After that the host
	// has given up on this VM, and the runner stops.
	reconnectAttempts  int
	reconnectBaseDelay time.Duration
	reconnectMaxDelay  time.Duration

	// idleTimeout is how long a stream may stay silent before the runner
	// treats it as lost. The host sends a heartbeat every
	// dispatch.DefaultHeartbeatInterval, so silence for this long means the
	// stream is dead even though no error arrived: a connection that the
	// restore of a VM reset without the guest noticing, for example.
	idleTimeout time.Duration

	// processEventAttempts bounds how often a process exit is offered to the
	// host. The exit is the only notice the host gets that a server is gone,
	// so it is retried across a reconnect rather than dropped.
	processEventAttempts int
	processEventDelay    time.Duration
}

var defaultBridgeTimings = bridgeTimings{
	firstRegisterAttempts: 20,
	firstRegisterDelay:    time.Second,
	reconnectAttempts:     180,
	reconnectBaseDelay:    250 * time.Millisecond,
	reconnectMaxDelay:     5 * time.Second,
	idleTimeout:           60 * time.Second,
	processEventAttempts:  5,
	processEventDelay:     time.Second,
}

// bridge is the runner's link to the orchestrator. It outlives the Register
// streams it opens: when one breaks, the runner registers again on the same
// bridge, and the Handler with its shell sessions and processes carries on.
type bridge struct {
	client     kvarnv1connect.BridgeServiceClient
	httpClient *http.Client
	token      string
	// secret proves to the host that a new Register comes from the runner
	// that registered first. It exists only in this process's memory: a VM
	// restored from a memory snapshot restores this process with it, and
	// nothing else needs it, so it is never written anywhere.
	secret  string
	handler *Handler
	// ctx lives as long as the bridge. Work that outlives one stream, such
	// as reporting the exit of a long-lived process, uses it.
	ctx     context.Context
	timings bridgeTimings

	mu sync.Mutex
	// connected is closed while a stream is up, and replaced with an open
	// channel when it ends.
	connected chan struct{}
}

func connectToOrchestrator(ctx context.Context, httpClient *http.Client, addr string, token string) error {
	return connectWithTimings(ctx, httpClient, addr, token, defaultBridgeTimings)
}

func connectWithTimings(ctx context.Context, httpClient *http.Client, addr string, token string, timings bridgeTimings) error {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	secret, err := newReconnectSecret()
	if err != nil {
		return err
	}

	h := NewHandler()
	defer h.Close()

	b := &bridge{
		client: kvarnv1connect.NewBridgeServiceClient(connect.NewClient(
			connecthttp.NewTransport(httpClient, addr, connecthttp.WithReadMaxBytes(0)),
		)),
		httpClient: httpClient,
		token:      token,
		secret:     secret,
		handler:    h,
		ctx:        ctx,
		timings:    timings,
		connected:  make(chan struct{}),
	}
	return b.run(ctx)
}

// newReconnectSecret makes the secret the runner registers with.
func newReconnectSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate reconnect secret: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// run registers with the orchestrator and serves its commands. When a stream
// breaks it registers again, until ctx ends or the attempts run out.
func (b *bridge) run(ctx context.Context) error {
	var (
		everRegistered bool
		attempts       int
	)
	for {
		established, err := b.serveStream(ctx)
		if ctx.Err() != nil {
			return fmt.Errorf("bridge: %w", ctx.Err())
		}

		if established {
			everRegistered = true
			attempts = 0
			slog.Warn("bridge stream lost; registering again", "error", err)
		} else {
			attempts++
			slog.Warn("failed to register with orchestrator, retrying", "attempt", attempts, "error", err)
		}

		var delay time.Duration
		if !everRegistered {
			if attempts >= b.timings.firstRegisterAttempts {
				return fmt.Errorf("register with orchestrator: failed after %d attempts: %w", attempts, err)
			}
			delay = b.timings.firstRegisterDelay
		} else {
			if attempts >= b.timings.reconnectAttempts {
				return fmt.Errorf("bridge lost and registering again failed after %d attempts: %w", attempts, err)
			}
			delay = b.timings.reconnectDelay(attempts)
		}

		// Pooled connections from before the break are dead after a VM
		// restore. A request sent on one fails without being retried, so
		// they are dropped before the next attempt dials.
		b.httpClient.CloseIdleConnections()

		select {
		case <-ctx.Done():
			return fmt.Errorf("bridge: %w", ctx.Err())
		case <-time.After(delay):
		}
	}
}

// reconnectDelay is the pause before reconnect attempt n (counting from 0).
// The first attempts come quickly because a resumed host is usually ready
// within a second; later ones back off so a host that is not coming back
// does not see a dial storm.
func (t bridgeTimings) reconnectDelay(n int) time.Duration {
	d := t.reconnectBaseDelay
	for range n {
		d *= 2
		if d >= t.reconnectMaxDelay {
			return t.reconnectMaxDelay
		}
	}
	return d
}

// recvResult is one Receive on the Register stream.
type recvResult struct {
	cmd *v1.RunnerCommand
	err error
}

// serveStream opens one Register stream and serves commands on it until it
// ends. established reports whether the host accepted the stream, which the
// host confirms with the first message it sends.
//
// Commands still running when the stream ends are cancelled. The host has
// already failed them as disconnected, and a command that went on would
// change the workspace after its caller was told it did not run.
func (b *bridge) serveStream(ctx context.Context) (established bool, _ error) {
	// Cancelling this context is how a command goroutine that can no longer
	// report its result brings the stream down: the Register stream is dialed
	// with it, so the receive loop below stops as well.
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	stream, err := b.client.Register(streamCtx, &v1.RegisterRequest{
		Token:           b.token,
		VmInfo:          gatherVmInfo(),
		ReconnectSecret: b.secret,
	})
	if err != nil {
		return false, fmt.Errorf("register: %w", err)
	}
	defer stream.Close()

	// Receive runs on its own goroutine so the loop below can notice a
	// stream that has gone silent.
	msgs := make(chan recvResult)
	go func() {
		for {
			cmd, err := stream.Receive()
			select {
			case msgs <- recvResult{cmd: cmd, err: err}:
			case <-streamCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	idleTimeout := b.timings.idleTimeout
	idle := time.NewTimer(idleTimeout)
	defer idle.Stop()

	var first *v1.RunnerCommand
	select {
	case r := <-msgs:
		if r.err != nil {
			return false, fmt.Errorf("register: %w", r.err)
		}
		first = r.cmd
	case <-idle.C:
		return false, fmt.Errorf("register: no answer from the orchestrator in %s", idleTimeout)
	case <-streamCtx.Done():
		return false, streamCtx.Err()
	}

	b.setConnected(true)
	defer b.setConnected(false)
	slog.Info("registered with orchestrator")

	// Commands are handled off the receive loop. Each one is its own unit of
	// work — a file read has nothing to do with a test suite — and running them
	// inline would mean every command for this VM waits out the longest one
	// ahead of it. A caller that issues several at once and gives each its own
	// deadline would then watch the cheap ones expire having never started.
	var (
		wg      sync.WaitGroup
		slots   = make(chan struct{}, maxConcurrentCommands)
		fatalMu sync.Mutex
		fatal   error
	)
	defer func() {
		// Stop the commands still in flight and let them unwind before the
		// stream they would report to is gone.
		cancelStream()
		wg.Wait()
	}()

	// failStream records why the stream cannot continue and stops it. The
	// first reason wins: the cancellation it triggers makes every later
	// command fail too, and those failures explain nothing.
	failStream := func(err error) {
		fatalMu.Lock()
		if fatal == nil {
			fatal = err
		}
		fatalMu.Unlock()
		cancelStream()
	}

	// dispatch starts one command. It returns false when the stream ended
	// while it waited for a free slot.
	dispatch := func(cmd *v1.RunnerCommand) bool {
		if cmd.GetHeartbeat() != nil {
			return true
		}
		slog.Info("received command", "command_id", cmd.CommandId)

		// Taking a slot before reading the next command is what makes the cap
		// backpressure rather than a queue: while the guest is saturated the
		// stream goes unread and the orchestrator's sends block.
		select {
		case slots <- struct{}{}:
		case <-streamCtx.Done():
			return false
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()

			result := handleCommand(streamCtx, b, cmd)
			// A result that cannot be encoded is a result the host waits for
			// until its own deadline, so nothing leaves here that the wire could
			// refuse.
			sanitizeForWire(result)
			if _, err := b.client.ReportResult(streamCtx, result); err != nil {
				slog.Error("failed to report command result; closing the stream",
					"command_id", cmd.CommandId, "command", commandKind(cmd), "error", err)
				failStream(fmt.Errorf("report result for command %s (%s): %w", cmd.CommandId, commandKind(cmd), err))
			}
		}()
		return true
	}

	var streamErr error
	if dispatch(first) {
	receive:
		for {
			// The idle clock runs only while the loop waits for the stream. A
			// loop that is held up by a full set of slots is not reading, and
			// the silence that causes is its own, not the host's.
			idle.Reset(idleTimeout)
			select {
			case r := <-msgs:
				if r.err != nil {
					if errors.Is(r.err, io.EOF) {
						streamErr = errors.New("orchestrator ended the command stream")
					} else {
						streamErr = fmt.Errorf("command stream error: %w", r.err)
					}
					break receive
				}
				if !dispatch(r.cmd) {
					break receive
				}
			case <-idle.C:
				streamErr = fmt.Errorf("no message from the orchestrator in %s", idleTimeout)
				break receive
			case <-streamCtx.Done():
				break receive
			}
		}
	}

	// The stream is over, so the commands still running have nowhere to report
	// to. Stopping and collecting them before reading fatal is what makes a
	// report failure the reason returned, rather than the stream error that
	// failure went on to cause.
	cancelStream()
	wg.Wait()

	fatalMu.Lock()
	reportErr := fatal
	fatalMu.Unlock()
	if reportErr != nil {
		return true, reportErr
	}
	if streamErr != nil {
		return true, streamErr
	}
	return true, fmt.Errorf("command stream: %w", streamCtx.Err())
}

// setConnected records whether a stream is up.
func (b *bridge) setConnected(up bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-b.connected:
		if !up {
			b.connected = make(chan struct{})
		}
	default:
		if up {
			close(b.connected)
		}
	}
}

// connectedCh returns a channel that is closed while a stream is up.
func (b *bridge) connectedCh() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connected
}

// isConnected reports whether a stream is up now.
func (b *bridge) isConnected() bool {
	select {
	case <-b.connectedCh():
		return true
	default:
		return false
	}
}

// reportOutput forwards output of a long-lived process. Output that arrives
// while no stream is up is dropped: it is a live view, and a dial for each
// chunk to a host that is not there helps nobody.
func (b *bridge) reportOutput(chunk *v1.OutputChunk) {
	if !b.isConnected() {
		return
	}
	b.client.ReportOutput(b.ctx, chunk)
}

// reportProcessEvent tells the host about a long-lived process. A failed
// report is retried in the background, each attempt after a stream is up
// again, so an exit during a reconnect still arrives.
func (b *bridge) reportProcessEvent(event *v1.ProcessEvent) {
	if b.isConnected() {
		_, err := b.client.ReportProcessEvent(b.ctx, event)
		if err == nil {
			return
		}
		slog.Warn("failed to report process event; retrying", "process_id", event.ProcessId, "error", err)
	}
	go func() {
		for attempt := range b.timings.processEventAttempts {
			select {
			case <-b.connectedCh():
			case <-b.ctx.Done():
				return
			}
			_, err := b.client.ReportProcessEvent(b.ctx, event)
			if err == nil {
				return
			}
			slog.Warn("failed to report process event", "process_id", event.ProcessId, "attempt", attempt+1, "error", err)
			select {
			case <-time.After(b.timings.processEventDelay):
			case <-b.ctx.Done():
				return
			}
		}
	}()
}

// handleCommand runs one command to completion and returns the result to report
// for it. It runs on its own goroutine, so a command that blocks — an exec, a
// dial to a port nothing is listening on — costs only itself.
func handleCommand(ctx context.Context, b *bridge, cmd *v1.RunnerCommand) *v1.CommandResult {
	h, client, token := b.handler, b.client, b.token
	result := &v1.CommandResult{
		CommandId: cmd.CommandId,
		Token:     token,
	}

	switch c := cmd.Command.(type) {
	case *v1.RunnerCommand_Exec:
		resp, execErr := h.Exec(ctx, c.Exec)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_Exec{Exec: resp}
		}
	case *v1.RunnerCommand_UploadFiles:
		resp, execErr := h.UploadFiles(ctx, c.UploadFiles)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_UploadFiles{UploadFiles: resp}
		}
	case *v1.RunnerCommand_ReadFile:
		resp, execErr := h.ReadFile(ctx, c.ReadFile)
		if execErr != nil {
			setFileError(result, execErr)
		} else {
			result.Result = &v1.CommandResult_ReadFile{ReadFile: resp}
		}
	case *v1.RunnerCommand_EditFile:
		resp, execErr := h.EditFile(ctx, c.EditFile)
		if execErr != nil {
			setFileError(result, execErr)
		} else {
			result.Result = &v1.CommandResult_EditFile{EditFile: resp}
		}
	case *v1.RunnerCommand_WriteFile:
		resp, execErr := h.WriteFile(ctx, c.WriteFile)
		if execErr != nil {
			setFileError(result, execErr)
		} else {
			result.Result = &v1.CommandResult_WriteFile{WriteFile: resp}
		}
	case *v1.RunnerCommand_CreateSession:
		resp, execErr := h.CreateSession(ctx, c.CreateSession)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_CreateSession{CreateSession: resp}
		}
	case *v1.RunnerCommand_SessionExec:
		onOutput := func(stdout, stderr string) {
			client.ReportOutput(ctx, &v1.OutputChunk{
				CommandId: cmd.CommandId,
				Token:     token,
				Stdout:    validText(stdout),
				Stderr:    validText(stderr),
			})
		}
		resp, execErr := h.SessionExecWithOutput(ctx, c.SessionExec, onOutput)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_SessionExec{SessionExec: resp}
		}
	case *v1.RunnerCommand_StartProcess:
		// Output and exit are keyed on the process ID, not the command ID:
		// the command that started the process completes immediately, and
		// everything the process goes on to do arrives long after.
		//
		// They also outlive the stream the start command came on, so they
		// report through the bridge rather than through this command's
		// context, which ends with that stream.
		onOutput := func(processID, stdout, stderr string) {
			b.reportOutput(&v1.OutputChunk{
				CommandId: processID,
				Token:     token,
				Stdout:    validText(stdout),
				Stderr:    validText(stderr),
			})
		}
		onExit := func(processID string, exitCode int32, exitErr error) {
			event := &v1.ProcessEvent{
				Token:     token,
				ProcessId: processID,
				Kind:      v1.ProcessEventKind_PROCESS_EVENT_KIND_EXITED,
				ExitCode:  exitCode,
			}
			if exitErr != nil {
				event.Error = exitErr.Error()
			}
			b.reportProcessEvent(event)
		}
		resp, execErr := h.StartProcessWithCallbacks(ctx, c.StartProcess, onOutput, onExit)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_StartProcess{StartProcess: resp}
		}
	case *v1.RunnerCommand_StopProcess:
		resp, execErr := h.StopProcess(ctx, c.StopProcess)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_StopProcess{StopProcess: resp}
		}
	case *v1.RunnerCommand_ListProcesses:
		resp, execErr := h.ListProcesses(ctx, c.ListProcesses)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_ListProcesses{ListProcesses: resp}
		}
	case *v1.RunnerCommand_CloseSession:
		resp, execErr := h.CloseSession(ctx, c.CloseSession)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_CloseSession{CloseSession: resp}
		}
	case *v1.RunnerCommand_DownloadFile:
		written, execErr := handleDownloadFile(ctx, client, token, c.DownloadFile)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_DownloadFileResult{DownloadFileResult: &v1.FileStreamResult{BytesWritten: written}}
		}
	case *v1.RunnerCommand_DialConnection:
		resp, execErr := handleDialConnection(ctx, client, token, c.DialConnection)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_DialConnection{DialConnection: resp}
		}
	case *v1.RunnerCommand_SetClock:
		if execErr := setClock(time.Unix(0, c.SetClock.UnixNano)); execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_SetClock{SetClock: &v1.SetClockResponse{}}
		}
	case *v1.RunnerCommand_UploadFile:
		written, execErr := handleUploadFile(ctx, client, token, c.UploadFile)
		if execErr != nil {
			result.Error = execErr.Error()
		} else {
			result.Result = &v1.CommandResult_UploadFileResult{UploadFileResult: &v1.FileStreamResult{BytesWritten: written}}
		}
	default:
		result.Error = "unknown command type"
	}

	return result
}

// commandKind names the kind of command for a log line, so a failure to report
// says what was being reported without dumping the command itself.
func commandKind(cmd *v1.RunnerCommand) string {
	if cmd.Command == nil {
		return "unknown"
	}
	return string(cmd.ProtoReflect().WhichOneof(cmd.ProtoReflect().Descriptor().Oneofs().ByName("command")).Name())
}

// handleDownloadFile calls DownloadFile on the orchestrator and writes the
// streamed data to a local file.
func handleDownloadFile(ctx context.Context, client kvarnv1connect.BridgeServiceClient, token string, cmd *v1.DownloadFileCommand) (int64, error) {
	stream, err := client.DownloadFile(ctx, &v1.DownloadFileRequest{
		TransferId: cmd.TransferId,
		Token:      token,
	})
	if err != nil {
		return 0, fmt.Errorf("call DownloadFile: %w", err)
	}
	defer stream.Close()

	// First chunk must be start metadata.
	first, err := stream.Receive()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, errors.New("empty download stream")
		}
		return 0, err
	}

	start := first.GetStart()
	if start == nil {
		return 0, errors.New("first chunk must be start metadata")
	}

	destPath := cmd.Path
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return 0, fmt.Errorf("create parent dirs: %w", err)
	}

	mode := os.FileMode(0o644)
	if start.Mode != 0 {
		mode = os.FileMode(start.Mode)
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, fmt.Errorf("create destination file: %w", err)
	}
	defer f.Close()

	var total int64
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return total, err
		}
		data := msg.GetData()
		if data == nil {
			continue
		}
		n, writeErr := f.Write(data)
		if writeErr != nil {
			return total, fmt.Errorf("write file: %w", writeErr)
		}
		total += int64(n)
	}

	// Fix ownership for files under /home/kvarn.
	chownToKvarn(destPath)

	return total, nil
}

// handleUploadFile reads a local file and streams it to the orchestrator via UploadFile.
func handleUploadFile(ctx context.Context, client kvarnv1connect.BridgeServiceClient, token string, cmd *v1.UploadFileCommand) (int64, error) {
	f, err := os.Open(cmd.Path)
	if err != nil {
		return 0, fmt.Errorf("open source file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat source file: %w", err)
	}

	uploadStream, err := client.UploadFile(ctx)
	if err != nil {
		return 0, err
	}

	// Ensure the stream is always closed, even on early errors.
	var streamClosed bool
	defer func() {
		if !streamClosed {
			uploadStream.CloseAndReceive()
		}
	}()

	// Send start metadata.
	if err := uploadStream.Send(&v1.FileStreamChunk{
		Payload: &v1.FileStreamChunk_Start{Start: &v1.FileStreamStart{
			TransferId: cmd.TransferId,
			Token:      token,
			Path:       cmd.Path,
			Size:       info.Size(),
			Mode:       uint32(info.Mode().Perm()),
		}},
	}); err != nil {
		return 0, fmt.Errorf("send start metadata: %w", err)
	}

	// Stream file data in chunks.
	buf := make([]byte, streamChunkSize)
	var total int64
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if err := uploadStream.Send(&v1.FileStreamChunk{
				Payload: &v1.FileStreamChunk_Data{Data: chunk},
			}); err != nil {
				return total, fmt.Errorf("send data chunk: %w", err)
			}
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return total, fmt.Errorf("read source file: %w", readErr)
		}
	}

	streamClosed = true
	resp, err := uploadStream.CloseAndReceive()
	if err != nil {
		return total, fmt.Errorf("close upload stream: %w", err)
	}

	return resp.BytesWritten, nil
}

// chownToKvarn changes file ownership to the kvarn user if it exists.
func chownToKvarn(path string) {
	u, err := user.Lookup("kvarn")
	if err != nil {
		return
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	os.Chown(path, uid, gid)
}

// setFileError reports a failed file command. An anchored failure that carries
// a fresh read of the file sends that read with the error, because the bridge
// carries the error itself only as text and the connect error detail the
// runner attaches it to would be lost.
func setFileError(result *v1.CommandResult, err error) {
	result.Error = err.Error()
	var ae *AnchoredError
	if errors.As(err, &ae) && ae.Snapshot != nil {
		result.ErrorSnapshot = ae.Snapshot
	}
}
