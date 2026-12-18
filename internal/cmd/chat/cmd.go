// Package chat implements the `kvarn chat` CLI: a line-based chat with the
// agent of an interactive session, plus one-shot commands that do each step
// of that chat from a script. Everything goes through the OrchestratorService,
// so a chat works the same against a local or a remote orchestrator.
package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"strconv"
	"strings"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Cmd is the parent command for `kvarn chat <subcommand>`.
type Cmd struct {
	Start     StartCmd     `cmd:"" help:"Start an interactive session and open its chat."`
	Attach    AttachCmd    `cmd:"" help:"Open the chat of an existing interactive session."`
	Send      SendCmd      `cmd:"" help:"Send one message to an interactive session."`
	Interrupt InterruptCmd `cmd:"" help:"Stop the turn an interactive session is running."`
	Submit    SubmitCmd    `cmd:"" help:"Validate the work of an interactive session and open or update its pull request."`
	Suspend   SuspendCmd   `cmd:"" help:"Suspend an interactive session now and give back its capacity."`
	Resume    ResumeCmd    `cmd:"" help:"Get a suspended interactive session a live VM again."`
	End       EndCmd       `cmd:"" help:"End an interactive session without delivering anything more."`
	Diff      DiffCmd      `cmd:"" help:"Print the changes an interactive session has made so far."`
	File      FileCmd      `cmd:"" help:"Print one file of the work of an interactive session."`
	Budget    BudgetCmd    `cmd:"" help:"Set the total an interactive session may spend, up to its ceiling."`
	Preview   PreviewCmd   `cmd:"" help:"Show or restart the preview an interactive session serves."`
}

// connectFlags are what every subcommand needs to reach the orchestrator.
// Embedded rather than declared on the parent so each subcommand's help lists
// them, matching the rest of the CLI.
type connectFlags struct {
	Addr   string `help:"Orchestrator address. Empty = the host-local socket if present, else http://localhost:8080." env:"KVARN_ADDR" default:""`
	APIKey string `help:"API key for the orchestrator." env:"KVARN_API_KEY" default:""`
}

func (c connectFlags) client() kvarnv1connect.OrchestratorServiceClient {
	return client.NewOrchestrator(client.Resolve(c.Addr), c.APIKey)
}

// osTerminal is the process's own terminal. Ctrl-C is caught for as long as
// the chat runs, because in the chat it interrupts a turn instead of ending
// the program.
func osTerminal() (terminal, func()) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	return terminal{
		lines:   readLines(os.Stdin),
		out:     os.Stdout,
		errOut:  os.Stderr,
		tty:     isTerminal(os.Stdin) && isTerminal(os.Stdout),
		signals: signals,
	}, func() { signal.Stop(signals) }
}

// AttachCmd opens the chat of a session that already exists.
type AttachCmd struct {
	connectFlags

	SessionID string `arg:"" name:"session-id" help:"Interactive session to chat with."`
	From      int64  `help:"Show only the events after this sequence; 0 shows the whole history first." default:"0"`
	Resume    bool   `help:"Resume a suspended session when the chat opens, so its VM is ready for the next message." default:"true" negatable:""`
}

func (c *AttachCmd) Run() error {
	t, stop := osTerminal()
	defer stop()
	return c.run(context.Background(), t)
}

func (c *AttachCmd) run(ctx context.Context, t terminal) error {
	v := newView(c.client(), c.SessionID, t)
	v.from = c.From
	v.resume = c.Resume
	return v.run(ctx)
}

// SendCmd sends one message, for a script that drives a session without the
// chat.
type SendCmd struct {
	connectFlags

	SessionID string   `arg:"" name:"session-id" help:"Interactive session to send to."`
	Text      string   `arg:"" optional:"" help:"The message, or - to read it from stdin. Leave it out to send the text of --file, or only the files of --attach."`
	File      string   `help:"Read the message from this file, or from stdin with -. The text is sent as it is, so it can have more than one line." placeholder:"PATH" default:""`
	Attach    []string `help:"File to send with the message, as [DELIVERY=]PATH (repeatable). Same rules as 'kvarn jobs start --attach'." placeholder:"[DELIVERY=]PATH" sep:"none"`

	IdempotencyKey string `help:"Key that makes the send safe to repeat: the session records a message with a given key once. Empty = a new key, which the command reuses for its own retries." default:""`
	JSON           bool   `help:"Emit JSON instead of text." name:"json"`
}

func (c *SendCmd) Run() error {
	return c.run(context.Background(), os.Stdin, os.Stdout)
}

func (c *SendCmd) run(ctx context.Context, in io.Reader, out io.Writer) error {
	text, err := readMessage(c.Text, c.File, in)
	if err != nil {
		return err
	}
	attachments, err := client.Attachments(c.Attach)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" && len(attachments) == 0 {
		return fmt.Errorf("the message is empty: give text, --file or --attach")
	}
	key := c.IdempotencyKey
	if key == "" {
		key = newIdempotencyKey()
	}
	resp, err := sendMessage(ctx, c.client(), &v1.SendMessageRequest{
		SessionId:      c.SessionID,
		Text:           text,
		Attachments:    attachments,
		IdempotencyKey: key,
	}, defaultBackoff)
	if err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	if c.JSON {
		return printJSON(out, resp)
	}
	switch {
	case resp.Duplicate:
		fmt.Fprintf(out, "The session already has this message (sequence %d); nothing new was sent.\n", resp.Sequence)
	case resp.Queued:
		fmt.Fprintf(out, "Message %d queued into the running turn.\n", resp.Sequence)
	default:
		fmt.Fprintf(out, "Message %d sent.\n", resp.Sequence)
	}
	return nil
}

// readMessage returns the text of a message given as an argument or with
// --file. "-" in either place reads in, so a script can pipe a message of any
// length and with any characters.
func readMessage(text, file string, in io.Reader) (string, error) {
	if text != "" && file != "" {
		return "", fmt.Errorf("give the message as an argument or with --file, not both")
	}
	switch {
	case text == "-" || file == "-":
		b, err := io.ReadAll(in)
		if err != nil {
			return "", fmt.Errorf("read message: %w", err)
		}
		return string(b), nil
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read message: %w", err)
		}
		return string(b), nil
	}
	return text, nil
}

// sessionArg is the one argument of the commands that act on a session.
type sessionArg struct {
	SessionID string `arg:"" name:"session-id" help:"Interactive session."`
}

// InterruptCmd stops the running turn.
type InterruptCmd struct {
	connectFlags
	sessionArg
}

func (c *InterruptCmd) Run() error {
	resp, err := c.client().InterruptSession(context.Background(), &v1.InterruptSessionRequest{SessionId: c.SessionID})
	return printRequested(os.Stdout, "Interrupt", resp, err)
}

// SubmitCmd delivers the work so far.
type SubmitCmd struct {
	connectFlags
	sessionArg

	PRText bool `name:"pr-text" help:"Also revise the title and description of the pull request when a person wrote or edited them. The agent keeps what is still correct and changes what the work made wrong or incomplete. Has no effect when the submit opens a new pull request."`
}

func (c *SubmitCmd) Run() error {
	return c.run(context.Background(), os.Stdout)
}

func (c *SubmitCmd) run(ctx context.Context, out io.Writer) error {
	resp, err := c.client().SubmitSession(ctx, &v1.SubmitSessionRequest{
		SessionId:             c.SessionID,
		RevisePullRequestText: c.PRText,
	})
	if err := printRequested(out, "Submit", resp, err); err != nil {
		return err
	}
	fmt.Fprintf(out, "Follow the progress with: kvarn chat attach %s\n", c.SessionID)
	return nil
}

// SuspendCmd suspends the session now.
type SuspendCmd struct {
	connectFlags
	sessionArg
}

func (c *SuspendCmd) Run() error {
	resp, err := c.client().SuspendSession(context.Background(), &v1.SuspendSessionRequest{SessionId: c.SessionID})
	return printRequested(os.Stdout, "Suspend", resp, err)
}

// ResumeCmd resumes a suspended session.
type ResumeCmd struct {
	connectFlags
	sessionArg
}

func (c *ResumeCmd) Run() error {
	resp, err := c.client().ResumeSession(context.Background(), &v1.ResumeSessionRequest{SessionId: c.SessionID})
	return printRequested(os.Stdout, "Resume", resp, err)
}

// EndCmd ends the session without delivering.
type EndCmd struct {
	connectFlags
	sessionArg

	Reason string `help:"Recorded on the session as its final message." default:""`
}

func (c *EndCmd) Run() error {
	resp, err := c.client().EndSession(context.Background(), &v1.EndSessionRequest{SessionId: c.SessionID, Reason: c.Reason})
	return printRequested(os.Stdout, "End", resp, err)
}

// printRequested prints the confirmation of a command whose progress arrives
// on the event stream.
func printRequested(out io.Writer, what string, resp stateful, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", strings.ToLower(what), err)
	}
	fmt.Fprintf(out, "%s requested (the session was %s).\n", what, resp.GetPreviousState())
	return nil
}

// BudgetCmd sets the session total of an interactive session, for a session
// that has spent its budget.
type BudgetCmd struct {
	connectFlags
	sessionArg

	USD  string `arg:"" name:"usd" help:"The new session total in USD, such as 40 or $40. It must be above what the session has spent and not above its ceiling."`
	JSON bool   `help:"Emit JSON instead of text." name:"json"`
}

func (c *BudgetCmd) Run() error {
	return c.run(context.Background(), os.Stdout)
}

func (c *BudgetCmd) run(ctx context.Context, out io.Writer) error {
	usd, err := parseUSD(c.USD)
	if err != nil {
		return err
	}
	resp, err := raiseBudget(ctx, c.client(), c.SessionID, usd)
	if err != nil {
		return err
	}
	if c.JSON {
		return printJSON(out, resp)
	}
	fmt.Fprintln(out, budgetSummary(resp))
	return nil
}

// parseUSD reads an amount in USD as a person types it: a number, with or
// without a leading dollar sign.
func parseUSD(s string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(s), "$"), 64)
	if err != nil || !(v > 0) || math.IsInf(v, 1) {
		return 0, fmt.Errorf("the budget must be a positive amount in USD, such as 40 or $40; got %q", s)
	}
	return v, nil
}

// raiseBudget asks the orchestrator to set the session total.
func raiseBudget(ctx context.Context, oc kvarnv1connect.OrchestratorServiceClient, id string, usd float64) (*v1.RaiseSessionBudgetResponse, error) {
	resp, err := oc.RaiseSessionBudget(ctx, &v1.RaiseSessionBudgetRequest{SessionId: id, MaxUsd: usd})
	if err != nil {
		return nil, fmt.Errorf("raise budget: %w", err)
	}
	return resp, nil
}

// budgetSummary is the confirmation of a raise.
func budgetSummary(resp *v1.RaiseSessionBudgetResponse) string {
	return fmt.Sprintf("Budget set to $%.2f ($%.2f spent, ceiling $%.2f).", resp.MaxUsd, resp.SpentUsd, resp.CeilingUsd)
}

// DiffCmd prints the session's changes against its starting commit.
type DiffCmd struct {
	connectFlags
	sessionArg

	MaxBytes int64 `name:"max-bytes" help:"Largest diff to return, in bytes; 0 lets the server decide." default:"0"`
	NameOnly bool  `name:"name-only" help:"Print only the paths that changed."`
	Live     bool  `help:"Read the VM's workspace as it is now, with the edits of a running turn, instead of the last checkpoint."`
	Follow   bool  `help:"Keep running and print the diff again each time the work changes, until the session ends. It reads the live workspace."`
	JSON     bool  `help:"Emit JSON instead of the diff." name:"json"`
}

func (c *DiffCmd) Run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return c.run(ctx, os.Stdout, os.Stderr)
}

func (c *DiffCmd) run(ctx context.Context, out, errOut io.Writer) error {
	if c.Follow {
		return c.follow(ctx, out, errOut)
	}
	resp, err := c.client().GetSessionDiff(ctx, &v1.GetSessionDiffRequest{
		SessionId: c.SessionID,
		MaxBytes:  c.MaxBytes,
		Source:    contentSource(c.Live),
	})
	if err != nil {
		return fmt.Errorf("get diff: %w", err)
	}
	if c.JSON {
		return printJSON(out, resp)
	}
	printFallback(errOut, resp.FallbackReason)
	printDiff(out, errOut, resp, c.NameOnly)
	return nil
}

// follow prints each diff WatchSessionDiff sends, with a line before each
// that says where it came from.
func (c *DiffCmd) follow(ctx context.Context, out, errOut io.Writer) error {
	stream, err := c.client().WatchSessionDiff(ctx, &v1.WatchSessionDiffRequest{
		SessionId: c.SessionID,
		MaxBytes:  c.MaxBytes,
	})
	if err != nil {
		return fmt.Errorf("watch diff: %w", err)
	}
	defer stream.Close()
	for {
		resp, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			fmt.Fprintln(errOut, "The session has ended.")
			return nil
		case err != nil && ctx.Err() != nil:
			return nil
		case err != nil:
			return fmt.Errorf("watch diff: %w", err)
		}
		if c.JSON {
			if err := printJSON(out, resp); err != nil {
				return err
			}
			continue
		}
		fmt.Fprintf(errOut, "== %s, revision %s ==\n", sourceName(resp.Source), shortRevision(resp.Revision))
		printFallback(errOut, resp.FallbackReason)
		printDiff(out, errOut, resp, c.NameOnly)
	}
}

// contentSource is the source a command with a --live flag asks for.
func contentSource(live bool) v1.SessionContentSource {
	if live {
		return v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE
	}
	return v1.SessionContentSource_SESSION_CONTENT_SOURCE_CHECKPOINT
}

// sourceName names the source an answer came from.
func sourceName(source v1.SessionContentSource) string {
	if source == v1.SessionContentSource_SESSION_CONTENT_SOURCE_LIVE {
		return "live workspace"
	}
	return "last checkpoint"
}

func shortRevision(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

// printFallback says why a live read used the checkpoint.
func printFallback(errOut io.Writer, reason string) {
	if reason != "" {
		fmt.Fprintf(errOut, "Showing the last checkpoint: %s.\n", reason)
	}
}

// FileCmd prints one file of the session's work.
type FileCmd struct {
	connectFlags
	sessionArg

	Path     string `arg:"" name:"path" help:"Path of the file, relative to the repository root."`
	Live     bool   `help:"Read the VM's workspace as it is now, with the edits of a running turn, instead of the last checkpoint."`
	Base     bool   `help:"Print the file as it is in the commit the session started from."`
	MaxBytes int64  `name:"max-bytes" help:"Largest content to return, in bytes; 0 lets the server decide." default:"0"`
	JSON     bool   `help:"Emit JSON instead of the content." name:"json"`
}

func (c *FileCmd) Run() error {
	return c.run(context.Background(), os.Stdout, os.Stderr)
}

func (c *FileCmd) run(ctx context.Context, out, errOut io.Writer) error {
	resp, err := c.client().GetSessionFile(ctx, &v1.GetSessionFileRequest{
		SessionId:   c.SessionID,
		Path:        c.Path,
		Source:      contentSource(c.Live),
		MaxBytes:    c.MaxBytes,
		IncludeBase: c.Base,
	})
	if err != nil {
		return fmt.Errorf("get file: %w", err)
	}
	if c.JSON {
		return printJSON(out, resp)
	}
	file, where := resp.File, sourceName(resp.Source)
	if c.Base {
		file, where = resp.Base, "base commit"
	} else {
		printFallback(errOut, resp.FallbackReason)
	}
	if !file.GetExists() {
		return fmt.Errorf("%s does not exist in the %s", c.Path, where)
	}
	switch file.Mode {
	case v1.FileMode_FILE_MODE_SYMLINK:
		fmt.Fprintf(errOut, "%s is a symbolic link to:\n", c.Path)
	case v1.FileMode_FILE_MODE_SUBMODULE:
		fmt.Fprintf(errOut, "%s is a submodule at commit:\n", c.Path)
	}
	if _, err := out.Write(file.Content); err != nil {
		return err
	}
	if file.Truncated {
		fmt.Fprintf(errOut, "The file was cut short; it has %d bytes in all.\n", file.Size)
	}
	return nil
}

// printDiff writes the diff to out as it came, so it can be piped to a pager
// or to git apply, and the notes about it to errOut.
func printDiff(out, errOut io.Writer, resp *v1.GetSessionDiffResponse, nameOnly bool) {
	if len(resp.ChangedPaths) == 0 && resp.Diff == "" {
		fmt.Fprintln(errOut, "No changes.")
		return
	}
	if nameOnly {
		for _, p := range resp.ChangedPaths {
			fmt.Fprintln(out, p)
		}
		return
	}
	fmt.Fprint(out, resp.Diff)
	if resp.Diff != "" && !strings.HasSuffix(resp.Diff, "\n") {
		fmt.Fprintln(out)
	}
	if resp.Truncated {
		fmt.Fprintf(errOut, "The diff was cut short; %d files changed in all.\n", len(resp.ChangedPaths))
	}
}

// printJSON writes a message as indented JSON with proto field names and
// default values, like the other commands' --json output.
func printJSON(out io.Writer, m proto.Message) error {
	b, err := protojson.MarshalOptions{
		Multiline:         true,
		Indent:            "  ",
		UseProtoNames:     true,
		EmitDefaultValues: true,
	}.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode json: %w", err)
	}
	fmt.Fprintln(out, string(b))
	return nil
}
