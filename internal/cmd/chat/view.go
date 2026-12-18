package chat

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/cmd/client"
	"github.com/aholstenson/kvarn/internal/session"
)

// view is the line-based chat with one interactive session. It prints the
// session's events as they arrive and reads lines from the user: a plain line
// is a message to the agent, a line that starts with "/" is a command, and the
// composer joins the lines of a message that has more than one.
//
// One goroutine owns all of its state and does all of its output. The event
// stream and the input each feed it through a channel, so a line the user types
// and an event that arrives at the same time cannot interleave mid-line.
type view struct {
	oc        kvarnv1connect.OrchestratorServiceClient
	sessionID string
	term      terminal
	printer   *client.Printer

	// from is the sequence to replay after; 0 shows the whole history.
	from int64
	// resume asks the orchestrator to resume a suspended session when the
	// view opens, so the VM is live by the time the user has typed a message.
	resume bool

	backoff func(attempt int) time.Duration
	newKey  func() string

	// state is the session state as the event stream last reported it.
	state string
	// turnActive is true between the start and the end of a turn.
	turnActive bool
	// interruptSent is true when Ctrl-C has already asked to interrupt the
	// current turn, so a second Ctrl-C detaches instead of asking again.
	interruptSent bool
	// choices are the suggested answers to the question the agent asked last.
	// They are cleared when the next turn starts.
	choices []string
	// staged are files added with /attach, sent with the next message.
	staged []stagedFile
	// composer holds a message that has more than one line until its last
	// line arrives.
	composer composer
	// confirmEnd holds the reason of an /end that waits for confirmation.
	confirmEnd *string
	// promptShown is true while the prompt is the last thing on the screen.
	promptShown bool
}

func newView(oc kvarnv1connect.OrchestratorServiceClient, sessionID string, t terminal) *view {
	return &view{
		oc:        oc,
		sessionID: sessionID,
		term:      t,
		printer:   client.NewPrinterTo(t.out, t.errOut),
		backoff:   defaultBackoff,
		newKey:    newIdempotencyKey,
	}
}

// run shows the chat until the session finishes or the user detaches.
// Detaching leaves the session as it is.
func (v *view) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := v.open(ctx); err != nil {
		return err
	}

	events := make(chan followEvent, 256)
	f := &follower{oc: v.oc, sessionID: v.sessionID, backoff: v.backoff}
	go f.run(ctx, v.from, events)

	fmt.Fprintf(v.term.out, "Chat with session %s. Type a message and press Enter; /help lists the commands.\n", v.sessionID)
	fmt.Fprintln(v.term.out, "Ctrl-C interrupts a running turn. Ctrl-D or /quit detaches; the session stays open.")
	v.showPrompt()

	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return ctx.Err()
			}
			if ev.done {
				v.clearPrompt()
				if ev.err != nil {
					return ev.err
				}
				fmt.Fprintf(v.term.out, "Session %s has finished.\n", v.sessionID)
				return nil
			}
			v.handleEvent(ev)
			// Draw the prompt only once a burst of events has been printed,
			// so a replayed history does not redraw it for every line.
			if len(events) > 0 {
				continue
			}
		case line, ok := <-v.term.lines:
			if !ok {
				if v.composer.active() {
					v.clearPrompt()
					fmt.Fprintln(v.term.errOut, "The input ended inside an unfinished message; nothing was sent.")
				}
				v.detach()
				return nil
			}
			// The user pressed Enter, so the prompt line is used up.
			v.promptShown = false
			if v.handleLine(ctx, line) {
				return nil
			}
		case <-v.term.signals:
			if v.handleSignal(ctx) {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		v.showPrompt()
	}
}

// open reads the session before the stream starts, so the view knows the
// state even when the history no longer holds the event that set it.
func (v *view) open(ctx context.Context) error {
	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	sess, err := v.oc.GetSession(callCtx, &v1.GetSessionRequest{SessionId: v.sessionID})
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	v.state = sess.State
	if !sess.Interactive {
		fmt.Fprintf(v.term.errOut, "Session %s is not interactive: it does not take messages. Its events follow.\n", v.sessionID)
	}
	if v.resume && sess.Interactive && isSuspended(session.State(sess.State)) {
		if _, err := v.oc.ResumeSession(callCtx, &v1.ResumeSessionRequest{SessionId: v.sessionID}); err != nil {
			fmt.Fprintf(v.term.errOut, "Could not resume the session: %v\n", err)
		}
	}
	return nil
}

func isSuspended(s session.State) bool {
	return s == session.StateSuspended || s == session.StateSuspending
}

// handleEvent records what an event says about the session, then prints it.
func (v *view) handleEvent(ev followEvent) {
	v.clearPrompt()
	if ev.notice != "" {
		fmt.Fprintln(v.term.errOut, ev.notice)
		return
	}
	switch e := ev.update.Event.(type) {
	case *v1.SessionUpdate_StateChange:
		v.state = e.StateChange.State
	case *v1.SessionUpdate_Turn:
		switch e.Turn.Phase {
		case v1.TurnPhase_TURN_PHASE_STARTED:
			v.turnActive = true
			v.choices = nil
		case v1.TurnPhase_TURN_PHASE_ENDED:
			v.turnActive = false
			v.interruptSent = false
			// Every outcome leaves the session waiting. The state change
			// that says so can come a moment later.
			if session.State(v.state) == session.StateRunning {
				v.state = string(session.StateAwaitingInput)
			}
		}
	case *v1.SessionUpdate_InputRequested:
		v.choices = e.InputRequested.Choices
	}
	v.printer.Print(ev.update)
}

// working reports whether the agent is busy with a turn. A message sent now
// joins that turn, and Ctrl-C interrupts it.
func (v *view) working() bool {
	return v.turnActive || session.State(v.state) == session.StateRunning
}

// mode names what the session does now, for the prompt.
func (v *view) mode() string {
	switch {
	case v.working():
		return "working"
	case session.State(v.state) == session.StateAwaitingInput:
		if len(v.choices) > 0 {
			return fmt.Sprintf("answer 1-%d", len(v.choices))
		}
		return "waiting"
	case v.state == "":
		return "connecting"
	default:
		return v.state
	}
}

// showPrompt draws the prompt when a person types at a terminal. The mode in
// front of it says whether the agent waits for the user or works on a turn.
func (v *view) showPrompt() {
	if !v.term.tty || v.promptShown {
		return
	}
	switch {
	case v.confirmEnd != nil:
		fmt.Fprint(v.term.out, "End the session? Type yes to confirm: ")
	case v.composer.active():
		fmt.Fprint(v.term.out, v.composer.prompt())
	case len(v.staged) > 0:
		fmt.Fprintf(v.term.out, "[%s, %s] you> ", v.mode(), countFiles(len(v.staged)))
	default:
		fmt.Fprintf(v.term.out, "[%s] you> ", v.mode())
	}
	v.promptShown = true
}

// clearPrompt removes the prompt before other output takes its line.
func (v *view) clearPrompt() {
	if !v.promptShown {
		return
	}
	fmt.Fprint(v.term.out, "\r\x1b[K")
	v.promptShown = false
}

// handleLine acts on one line of input. It returns true when the user
// detaches.
func (v *view) handleLine(ctx context.Context, line string) bool {
	if v.confirmEnd != nil {
		reason := *v.confirmEnd
		v.confirmEnd = nil
		if answer := strings.ToLower(strings.TrimSpace(line)); answer == "yes" || answer == "y" {
			v.end(ctx, reason)
		} else {
			fmt.Fprintln(v.term.out, "The session stays open.")
		}
		return false
	}

	// A command is one line. Inside a message that has more than one line,
	// a line that starts with "/" is text like any other.
	if !v.composer.active() {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") {
			return v.command(ctx, trimmed)
		}
	}
	msg, done := v.composer.add(line)
	if done {
		v.message(ctx, msg)
	}
	return false
}

// message sends a message the user finished. A block is sent as it was
// written; the other forms keep the shortcuts of a single line.
func (v *view) message(ctx context.Context, msg composed) {
	text := msg.text
	if !msg.block {
		lead := strings.TrimLeft(text, " \t")
		switch {
		case strings.HasPrefix(lead, "//"):
			// The escape for a message that starts with a slash.
			text = lead[1:]
			if !msg.multi {
				text = strings.TrimSpace(text)
			}
		case !msg.multi:
			if n, err := strconv.Atoi(strings.TrimSpace(text)); err == nil && n >= 1 && n <= len(v.choices) {
				text = v.choices[n-1]
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		// An empty line is not a message. An empty block or continuation
		// is a mistake the user must hear about.
		if msg.multi {
			fmt.Fprintln(v.term.errOut, "The message is empty; nothing was sent.")
		}
		return
	}
	v.send(ctx, text)
}

// send sends one message, with the staged files, under a key of its own. The
// retries inside sendMessage reuse that key, so a message is never recorded
// twice. The staged files stay when the send fails, so the user can send the
// message again without attaching them again.
func (v *view) send(ctx context.Context, text string) {
	req := &v1.SendMessageRequest{
		SessionId:      v.sessionID,
		Text:           text,
		Attachments:    client.AttachmentsToProto(stagedFiles(v.staged)),
		IdempotencyKey: v.newKey(),
	}
	resp, err := sendMessage(ctx, v.oc, req, v.backoff)
	if err != nil {
		fmt.Fprintf(v.term.errOut, "Message not sent: %v\n", err)
		if len(v.staged) > 0 {
			fmt.Fprintf(v.term.errOut, "The %s stay staged for the next message.\n", countFiles(len(v.staged)))
		}
		return
	}
	if len(v.staged) > 0 {
		fmt.Fprintf(v.term.out, "Sent with %s.\n", countFiles(len(v.staged)))
	}
	v.staged = nil
	v.choices = nil
	switch {
	case resp.Duplicate:
		fmt.Fprintln(v.term.out, "The session already has this message.")
	case resp.Queued:
		fmt.Fprintln(v.term.out, "Queued: the agent reads the message between two of its steps.")
	}
}

const helpText = `Type a message and press Enter to send it to the agent. When the agent asks
a question with numbered choices, type the number to answer with that choice.

A message with more than one line:
  End a line with \ to continue the message on the next line.
  Or type """ on a line of its own, then the text, then """ again. The text
  between the two """ lines is sent as it is, so use this form to paste.
  Inside a message, a line that starts with / is text, not a command.
  Ctrl-C discards an unfinished message.

  /submit [pr-text]    Validate the work and open or update the pull request.
                       With pr-text, also revise the pull request's title
                       and description when a person wrote them.
  /interrupt           Stop the running turn. The session stays open.
  /suspend             Save the VM to disk and give back its capacity now.
  /resume              Get a live VM again for a suspended session.
  /diff [MAX-BYTES]    Show the changes against the starting commit, as of
                       the last checkpoint.
  /diff live [MAX]     Show the changes in the VM's workspace now, with the
                       edits of a running turn. It says when it shows the
                       last checkpoint instead, and why.
  /budget USD          Set the total the session may spend, up to its ceiling.
  /attach [D=]PATH...  Stage files for the next message (D: auto, vm, prompt,
                       both). Put a path with spaces in quotes.
  /attachments         List the staged files.
  /unattach            Remove all staged files.
  /send                Send the staged files without text.
  /end [REASON]        End the session. Work since the last submit is discarded.
  /quit                Leave the chat. The session stays open (also Ctrl-D).
  /help                Show this help.

Start a line with // to send a message that starts with /.
Ctrl-C interrupts a running turn; at the prompt it leaves the chat.`

// command runs one slash command. It returns true when the user detaches.
func (v *view) command(ctx context.Context, line string) bool {
	name, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)

	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	id := v.sessionID

	switch name {
	case "/help", "/?":
		fmt.Fprintln(v.term.out, helpText)
	case "/quit", "/exit", "/detach":
		v.detach()
		return true
	case "/interrupt":
		v.report("Interrupt", wrap(v.oc.InterruptSession(callCtx, &v1.InterruptSessionRequest{SessionId: id})))
	case "/submit":
		if arg != "" && arg != "pr-text" {
			fmt.Fprintln(v.term.errOut, "Usage: /submit [pr-text]")
			break
		}
		v.report("Submit", wrap(v.oc.SubmitSession(callCtx, &v1.SubmitSessionRequest{
			SessionId:             id,
			RevisePullRequestText: arg == "pr-text",
		})))
	case "/suspend":
		v.report("Suspend", wrap(v.oc.SuspendSession(callCtx, &v1.SuspendSessionRequest{SessionId: id})))
	case "/resume":
		v.report("Resume", wrap(v.oc.ResumeSession(callCtx, &v1.ResumeSessionRequest{SessionId: id})))
	case "/diff":
		live, maxBytes, err := parseDiffArgs(arg)
		if err != nil {
			fmt.Fprintln(v.term.errOut, "Usage: /diff [live] [MAX-BYTES]")
			break
		}
		resp, err := v.oc.GetSessionDiff(callCtx, &v1.GetSessionDiffRequest{
			SessionId: id,
			MaxBytes:  maxBytes,
			Source:    contentSource(live),
		})
		if err != nil {
			fmt.Fprintf(v.term.errOut, "Diff failed: %v\n", err)
			break
		}
		if live {
			// Say where the diff came from, because a live read can fall
			// back to the checkpoint.
			fmt.Fprintf(v.term.errOut, "== %s, revision %s ==\n", sourceName(resp.Source), shortRevision(resp.Revision))
			printFallback(v.term.errOut, resp.FallbackReason)
		}
		printDiff(v.term.out, v.term.errOut, resp, false)
	case "/budget":
		usd, err := parseUSD(arg)
		if err != nil {
			fmt.Fprintf(v.term.errOut, "Usage: /budget USD (%v)\n", err)
			break
		}
		resp, err := raiseBudget(callCtx, v.oc, id, usd)
		if err != nil {
			fmt.Fprintf(v.term.errOut, "Budget not changed: %v\n", err)
			break
		}
		fmt.Fprintln(v.term.out, budgetSummary(resp))
	case "/attach":
		v.attach(arg)
	case "/attachments":
		v.listStaged()
	case "/unattach":
		if len(v.staged) == 0 {
			fmt.Fprintln(v.term.out, "No files are staged.")
			break
		}
		fmt.Fprintf(v.term.out, "Removed %s. The next message goes without files.\n", countFiles(len(v.staged)))
		v.staged = nil
	case "/send":
		switch {
		case arg != "":
			fmt.Fprintln(v.term.errOut, "Usage: /send (it sends the staged files; type text as a message)")
		case len(v.staged) == 0:
			fmt.Fprintln(v.term.errOut, "No files are staged. Stage them with /attach, or type a message.")
		default:
			v.send(ctx, "")
		}
	case "/end":
		reason := arg
		v.confirmEnd = &reason
		fmt.Fprintln(v.term.out, "Ending the session discards the work done since the last submit.")
		if !v.term.tty {
			fmt.Fprintln(v.term.out, "Type yes to confirm.")
		}
	default:
		fmt.Fprintf(v.term.errOut, "Unknown command %s. Type /help for the commands, or start the line with // to send it as a message.\n", name)
	}
	return false
}

// parseDiffArgs reads the arguments of /diff: the word "live" and a largest
// size in bytes, both optional and in any order.
func parseDiffArgs(arg string) (live bool, maxBytes int64, err error) {
	sized := false
	for _, field := range strings.Fields(arg) {
		if strings.EqualFold(field, "live") && !live {
			live = true
			continue
		}
		n, perr := strconv.ParseInt(field, 10, 64)
		if perr != nil || n < 0 || sized {
			return false, 0, fmt.Errorf("unexpected argument %q", field)
		}
		maxBytes, sized = n, true
	}
	return live, maxBytes, nil
}

// attach stages files for the next message. The files are checked together
// with the files staged before, with the rules the orchestrator applies, so a
// file that would make the message fail is refused now and nothing of this
// call is staged.
func (v *view) attach(arg string) {
	paths, err := splitArgs(arg)
	if err == nil && len(paths) == 0 {
		err = fmt.Errorf("give at least one path")
	}
	if err != nil {
		fmt.Fprintf(v.term.errOut, "Usage: /attach [DELIVERY=]PATH... (%v)\n", err)
		return
	}
	added, err := stageFiles(v.staged, paths)
	if err != nil {
		fmt.Fprintf(v.term.errOut, "Nothing staged: %v\n", err)
		return
	}
	v.staged = append(v.staged, added...)
	for _, f := range added {
		fmt.Fprintf(v.term.out, "Staged %s.\n", f.describe())
	}
	fmt.Fprintf(v.term.out, "The next message sends %s (%s).\n", countFiles(len(v.staged)), formatBytes(stagedBytes(v.staged)))
}

// listStaged prints the files that go with the next message.
func (v *view) listStaged() {
	if len(v.staged) == 0 {
		fmt.Fprintln(v.term.out, "No files are staged.")
		return
	}
	for _, f := range v.staged {
		fmt.Fprintf(v.term.out, "  %s from %s\n", f.describe(), f.path)
	}
	fmt.Fprintf(v.term.out, "The next message sends %s (%s).\n", countFiles(len(v.staged)), formatBytes(stagedBytes(v.staged)))
}

func (v *view) end(ctx context.Context, reason string) {
	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	v.report("End", wrap(v.oc.EndSession(callCtx, &v1.EndSessionRequest{SessionId: v.sessionID, Reason: reason})))
}

// handleSignal acts on Ctrl-C: during an unfinished message it discards the
// message, the first one during a turn asks to interrupt it, any other one
// detaches. It returns true when the user detaches.
func (v *view) handleSignal(ctx context.Context) bool {
	v.clearPrompt()
	if v.composer.active() {
		v.composer.reset()
		fmt.Fprintln(v.term.out, "Discarded the unfinished message.")
		return false
	}
	if !v.working() || v.interruptSent {
		v.detach()
		return true
	}
	v.interruptSent = true
	callCtx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if _, err := v.oc.InterruptSession(callCtx, &v1.InterruptSessionRequest{SessionId: v.sessionID}); err != nil {
		fmt.Fprintf(v.term.errOut, "Interrupt failed: %v\n", err)
	} else {
		fmt.Fprintln(v.term.out, "Interrupting the turn. Press Ctrl-C again to detach.")
	}
	return false
}

func (v *view) detach() {
	v.clearPrompt()
	fmt.Fprintf(v.term.out, "Detached. The session stays open; return with: kvarn chat attach %s\n", v.sessionID)
}

// stateful is a response that says the state the session was in.
type stateful interface {
	GetPreviousState() string
}

// wrap turns a typed response and its error into one value for report.
func wrap[T stateful](resp T, err error) func() (string, error) {
	return func() (string, error) {
		if err != nil {
			return "", err
		}
		return resp.GetPreviousState(), nil
	}
}

// report prints the result of a command. Its progress arrives on the event
// stream, so a short confirmation is enough here.
func (v *view) report(what string, result func() (string, error)) {
	prev, err := result()
	if err != nil {
		fmt.Fprintf(v.term.errOut, "%s failed: %v\n", what, err)
		return
	}
	fmt.Fprintf(v.term.out, "%s requested (the session was %s).\n", what, prev)
}
