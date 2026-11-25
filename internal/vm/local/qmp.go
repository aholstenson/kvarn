package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"
)

// qmpDefaultTimeout bounds one QMP command when the context has no deadline,
// so a QEMU that stops answering cannot hold a caller forever.
const qmpDefaultTimeout = 30 * time.Second

// qmpPollInterval is how often a migration is polled for its status.
const qmpPollInterval = 50 * time.Millisecond

// qmpMaxBandwidth is the migration bandwidth limit for a save, in bytes per
// second. QEMU limits a migration to 128 MiB/s by default, so that a live
// migration leaves bandwidth for the guest. A save runs with the vCPUs
// stopped, so the limit only makes the guest wait longer. The value is far
// above any disk and below the largest value QEMU accepts.
const qmpMaxBandwidth = 1 << 40

// qmpClient is one session on a QEMU Machine Protocol socket. QEMU serves one
// client at a time on the socket, so a caller opens a session for one
// operation and closes it after.
type qmpClient struct {
	conn   net.Conn
	dec    *json.Decoder
	nextID int
}

// qmpError is an error reply from QEMU.
type qmpError struct {
	Command string
	Class   string `json:"class"`
	Desc    string `json:"desc"`
}

func (e *qmpError) Error() string {
	return fmt.Sprintf("QMP %s: %s: %s", e.Command, e.Class, e.Desc)
}

// qmpMessage is any message QEMU sends: a greeting, a reply or an event.
type qmpMessage struct {
	QMP    json.RawMessage `json:"QMP,omitempty"`
	Event  string          `json:"event,omitempty"`
	Return json.RawMessage `json:"return,omitempty"`
	Error  *qmpError       `json:"error,omitempty"`
	ID     json.RawMessage `json:"id,omitempty"`
}

// dialQMP connects to the QMP socket at path and leaves capabilities
// negotiation. QEMU creates the socket some time after it starts, so a
// missing or refused socket is tried again until ctx ends.
func dialQMP(ctx context.Context, path string) (*qmpClient, error) {
	var d net.Dialer
	var conn net.Conn
	for {
		var err error
		conn, err = d.DialContext(ctx, "unix", path)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("connect to QMP socket: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect to QMP socket: %w", errors.Join(ctx.Err(), err))
		case <-time.After(100 * time.Millisecond):
		}
	}

	c := &qmpClient{conn: conn, dec: json.NewDecoder(conn)}
	stop := c.deadline(ctx)
	defer stop()
	var greeting qmpMessage
	if err := c.dec.Decode(&greeting); err != nil {
		conn.Close()
		return nil, fmt.Errorf("read QMP greeting: %w", err)
	}
	if greeting.QMP == nil {
		conn.Close()
		return nil, errors.New("read QMP greeting: not a QMP server")
	}
	if err := c.execute(ctx, "qmp_capabilities", nil, nil); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *qmpClient) Close() error { return c.conn.Close() }

// deadline applies the deadline of ctx to the connection, and cuts the
// connection short when ctx is cancelled. The returned func undoes the
// cancellation hook.
func (c *qmpClient) deadline(ctx context.Context) func() bool {
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(qmpDefaultTimeout)
	}
	_ = c.conn.SetDeadline(dl)
	return context.AfterFunc(ctx, func() { _ = c.conn.SetDeadline(time.Now()) })
}

// execute runs one command and decodes its return value into result, which
// can be nil. Events that arrive before the reply are skipped.
func (c *qmpClient) execute(ctx context.Context, command string, args any, result any) error {
	stop := c.deadline(ctx)
	defer stop()

	c.nextID++
	id := c.nextID
	req := struct {
		Execute   string `json:"execute"`
		Arguments any    `json:"arguments,omitempty"`
		ID        int    `json:"id"`
	}{command, args, id}
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode QMP %s: %w", command, err)
	}
	if _, err := c.conn.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("send QMP %s: %w", command, err)
	}

	want, _ := json.Marshal(id)
	for {
		var msg qmpMessage
		if err := c.dec.Decode(&msg); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("QMP %s: %w", command, ctx.Err())
			}
			return fmt.Errorf("read QMP %s reply: %w", command, err)
		}
		if msg.Event != "" || (msg.Return == nil && msg.Error == nil) {
			continue
		}
		if msg.ID != nil && string(msg.ID) != string(want) {
			continue
		}
		if msg.Error != nil {
			msg.Error.Command = command
			return msg.Error
		}
		if result == nil {
			return nil
		}
		if err := json.Unmarshal(msg.Return, result); err != nil {
			return fmt.Errorf("decode QMP %s reply: %w", command, err)
		}
		return nil
	}
}

// quit tells QEMU to exit. QEMU can close the socket before the reply
// arrives, which is a success here.
func (c *qmpClient) quit(ctx context.Context) error {
	err := c.execute(ctx, "quit", nil, nil)
	var qerr *qmpError
	if err == nil || errors.As(err, &qerr) {
		return err
	}
	if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// status returns the run state of the VM, for example "running" or "paused".
func (c *qmpClient) status(ctx context.Context) (string, error) {
	var st struct {
		Status string `json:"status"`
	}
	if err := c.execute(ctx, "query-status", nil, &st); err != nil {
		return "", err
	}
	return st.Status, nil
}

// pause stops the vCPUs. A paused VM stays paused.
func (c *qmpClient) pause(ctx context.Context) error {
	st, err := c.status(ctx)
	if err != nil {
		return err
	}
	switch st {
	case "paused":
		return nil
	case "running":
		return c.execute(ctx, "stop", nil, nil)
	default:
		return fmt.Errorf("VM cannot be paused in state %s", st)
	}
}

// unpause starts the vCPUs again. A running VM stays running. A VM whose
// state was saved ("postmigrate") can continue too, which is how a suspend
// that fails after the save gives the VM back.
func (c *qmpClient) unpause(ctx context.Context) error {
	st, err := c.status(ctx)
	if err != nil {
		return err
	}
	switch st {
	case "running":
		return nil
	case "paused", "postmigrate":
		return c.execute(ctx, "cont", nil, nil)
	default:
		return fmt.Errorf("VM cannot be unpaused in state %s", st)
	}
}

// version returns the version of the running QEMU.
func (c *qmpClient) version(ctx context.Context) (qemuVersion, error) {
	var v struct {
		QEMU qemuVersion `json:"qemu"`
	}
	if err := c.execute(ctx, "query-version", nil, &v); err != nil {
		return qemuVersion{}, err
	}
	return v.QEMU, nil
}

// machineType returns the versioned machine type that alias names in the
// running QEMU.
func (c *qmpClient) machineType(ctx context.Context, alias string) (string, error) {
	var machines []qemuMachine
	if err := c.execute(ctx, "query-machines", nil, &machines); err != nil {
		return "", err
	}
	return resolveMachineType(machines, alias)
}

// saveState writes the device and memory state of the VM through uri and
// waits until it is complete. The caller stops the vCPUs first, so the stream
// is one pass over memory that nothing changes. If ctx ends first, the
// migration is cancelled, so the VM can continue.
func (c *qmpClient) saveState(ctx context.Context, uri string) error {
	if err := c.execute(ctx, "migrate-set-parameters", map[string]any{"max-bandwidth": qmpMaxBandwidth}, nil); err != nil {
		return err
	}
	if err := c.execute(ctx, "migrate", map[string]any{"uri": uri}, nil); err != nil {
		return err
	}
	err := c.waitMigration(ctx)
	if err == nil || ctx.Err() == nil {
		return err
	}
	// The migration still runs. Cancel it and wait until QEMU agrees, so
	// the caller can continue the VM.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if cerr := c.execute(cctx, "migrate_cancel", nil, nil); cerr != nil {
		return errors.Join(err, cerr)
	}
	if werr := c.waitMigration(cctx); werr != nil && !errors.Is(werr, errMigrationCancelled) {
		return errors.Join(err, werr)
	}
	return err
}

// loadState reads the state of a VM started with "-incoming defer" from uri
// and waits until it is loaded.
func (c *qmpClient) loadState(ctx context.Context, uri string) error {
	if err := c.execute(ctx, "migrate-incoming", map[string]any{"uri": uri}, nil); err != nil {
		return err
	}
	return c.waitMigration(ctx)
}

var errMigrationCancelled = errors.New("migration cancelled")

// waitMigration polls query-migrate until the migration ends. The source and
// the destination of a migration both report their side of it.
func (c *qmpClient) waitMigration(ctx context.Context) error {
	for {
		var info struct {
			Status    string `json:"status"`
			ErrorDesc string `json:"error-desc"`
		}
		if err := c.execute(ctx, "query-migrate", nil, &info); err != nil {
			return err
		}
		switch info.Status {
		case "completed":
			return nil
		case "failed":
			if info.ErrorDesc == "" {
				info.ErrorDesc = "no reason given"
			}
			return fmt.Errorf("migration failed: %s", info.ErrorDesc)
		case "cancelled":
			return errMigrationCancelled
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("migration did not complete: %w", ctx.Err())
		case <-time.After(qmpPollInterval):
		}
	}
}
