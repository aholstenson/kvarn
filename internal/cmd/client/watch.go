package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/gen/kvarn/v1/kvarnv1connect"
	"github.com/aholstenson/kvarn/internal/boottime"
)

// WatchSession streams a session's events to stdout/stderr until it reaches a
// terminal state. Shared by the commands that start work and then follow it.
func WatchSession(ctx context.Context, oc kvarnv1connect.OrchestratorServiceClient, sessionID string) error {
	return WatchSessionFrom(ctx, oc, sessionID, 0)
}

// WatchSessionFrom is WatchSession resumed from a cursor: only events after
// fromSeq are delivered, so a client that has already seen part of the history
// does not print it twice. Zero replays everything the store still holds.
func WatchSessionFrom(ctx context.Context, oc kvarnv1connect.OrchestratorServiceClient, sessionID string, fromSeq int64) error {
	stream, err := oc.WatchSession(ctx, &v1.WatchSessionRequest{
		SessionId:    sessionID,
		FromSequence: fromSeq,
	})
	if err != nil {
		return fmt.Errorf("watch session: %w", err)
	}
	defer stream.Close()

	printer := NewPrinter()
	for {
		msg, err := stream.Receive()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("watch stream: %w", err)
		}
		printer.Print(msg)
	}

	return nil
}

// Printer renders a session's events for a human, on stdout unless the event
// reports a failure. Replaying history and following a live stream print the
// same way because they are the same events, one from the store and one from
// the hub.
//
// Every line starts with the time the event happened, in local time, so a
// person can see how long a quiet stretch has lasted. Lines that belong to a
// sub-agent run are indented under the parent and carry the run's identifier,
// because several runs can be active at once and their lines interleave.
//
// It is stateful for one reason: how long the model spent on a turn is the
// difference between two events, and the events carry the times to subtract.
type Printer struct {
	out    io.Writer
	errOut io.Writer
	loc    *time.Location
	// turnStart is when the model call currently in flight began, per agent.
	turnStart map[string]time.Time
}

// NewPrinter returns a Printer for one stream of events. Reuse it across the
// whole stream; a fresh one for each event would forget when the turn started.
func NewPrinter() *Printer {
	return newPrinter(os.Stdout, os.Stderr, time.Local)
}

// NewPrinterTo is NewPrinter with the output and error streams given, for a
// command that draws other text between the events, such as a prompt.
func NewPrinterTo(out, errOut io.Writer) *Printer {
	return newPrinter(out, errOut, time.Local)
}

func newPrinter(out, errOut io.Writer, loc *time.Location) *Printer {
	return &Printer{
		out:       out,
		errOut:    errOut,
		loc:       loc,
		turnStart: make(map[string]time.Time),
	}
}

// Print renders one session event.
func (p *Printer) Print(update *v1.SessionUpdate) {
	at := updateTime(update)
	switch e := update.Event.(type) {
	case *v1.SessionUpdate_StateChange:
		sc := e.StateChange
		if sc.Error != "" {
			p.line(p.errOut, at, "", "[%s] %s: %s", sc.State, sc.Message, sc.Error)
		} else {
			p.line(p.out, at, "", "[%s] %s", sc.State, sc.Message)
		}
	case *v1.SessionUpdate_AgentTurn:
		p.printTurn(e.AgentTurn, at)
	case *v1.SessionUpdate_AgentRetry:
		p.printRetry(e.AgentRetry, at)
	case *v1.SessionUpdate_SubAgent:
		p.printSubAgent(e.SubAgent, at)
	case *v1.SessionUpdate_AgentMessage:
		// Only the parent's final answer is printed, and without a time, so
		// it can be copied as it is. A sub-agent's answer goes to the parent,
		// and its finished line already says that it arrived.
		if e.AgentMessage.Final && e.AgentMessage.AgentId == "" {
			fmt.Fprintln(p.out, e.AgentMessage.Text)
		}
	case *v1.SessionUpdate_AgentToolUse:
		tu := e.AgentToolUse
		if tu.AgentId == "" {
			p.line(p.out, at, "", "=> %s %s", tu.ToolId, toolArguments(tu.ToolId, tu.ArgumentsJson))
		} else {
			p.line(p.out, at, tu.AgentId, "%s => %s %s", tu.AgentId, tu.ToolId, tu.ArgumentsJson)
		}
	case *v1.SessionUpdate_AgentToolResult:
		tr := e.AgentToolResult
		if !tr.IsError {
			break
		}
		if tr.AgentId == "" {
			p.line(p.errOut, at, "", "   error: %s", tr.Result)
		} else {
			p.line(p.errOut, at, tr.AgentId, "%s error: %s", tr.AgentId, tr.Result)
		}
	case *v1.SessionUpdate_PullRequestCreated:
		pr := e.PullRequestCreated
		p.line(p.out, at, "", "[pr] %s (%s)", pr.Url, pr.Branch)
	case *v1.SessionUpdate_VmInfo:
		vi := e.VmInfo
		p.line(p.out, at, "", "[vm] %d cores, %d MB memory, %d/%d MB disk",
			vi.CpuCount, vi.MemTotalMb, vi.DiskUsedMb, vi.DiskTotalMb)
	case *v1.SessionUpdate_DependencyOutput:
		// The chunks carry their own line breaks, so they are written as
		// they come rather than through line.
		do := e.DependencyOutput
		if do.Stdout != "" {
			fmt.Fprintf(p.out, "%s[deps] %s", p.stamp(at), do.Stdout)
		}
		if do.Stderr != "" {
			fmt.Fprintf(p.errOut, "%s[deps] %s", p.stamp(at), do.Stderr)
		}
	case *v1.SessionUpdate_CacheProgress:
		cp := e.CacheProgress
		action := "saving"
		if cp.Restoring {
			action = "restoring"
		}
		p.line(p.out, at, "", "[cache] %s %s (%d/%d)", action, cp.Path, cp.Index, cp.Total)
	case *v1.SessionUpdate_UserMessage:
		p.printUserMessage(e.UserMessage, at)
	case *v1.SessionUpdate_InputRequested:
		p.printInputRequested(e.InputRequested, at)
	case *v1.SessionUpdate_Turn:
		p.printSessionTurn(e.Turn, at)
	case *v1.SessionUpdate_Lifecycle:
		p.printLifecycle(e.Lifecycle, at)
	case *v1.SessionUpdate_Checkpoint:
		ck := e.Checkpoint
		p.line(p.out, at, "", "[checkpoint] %s, %s changed", shortCommit(ck.Commit), pluralFiles(ck.ChangedFiles))
	case *v1.SessionUpdate_Budget:
		p.printBudget(e.Budget, at)
	case *v1.SessionUpdate_BootTiming:
		p.line(p.out, at, "", "[boot] %s", bootTimingSummary(e.BootTiming))
	case *v1.SessionUpdate_Preview:
		p.printSessionPreview(e.Preview, at)
	}
}

// printSessionPreview renders a change of the preview a chat serves, with its
// URLs, so they can be opened from the line. A failure goes to stderr.
func (p *Printer) printSessionPreview(sp *v1.SessionPreview, at time.Time) {
	urls := make([]string, 0, len(sp.Sites))
	for _, site := range sp.Sites {
		urls = append(urls, site.Url)
	}
	where := strings.Join(urls, " ")
	switch sp.State {
	case v1.SessionPreviewState_SESSION_PREVIEW_STATE_STARTING:
		p.line(p.out, at, "", "[preview] starting: %s", where)
	case v1.SessionPreviewState_SESSION_PREVIEW_STATE_READY:
		p.line(p.out, at, "", "[preview] ready: %s", where)
	case v1.SessionPreviewState_SESSION_PREVIEW_STATE_FAILED:
		p.line(p.errOut, at, "", "[preview] failed: %s", sp.Error)
	case v1.SessionPreviewState_SESSION_PREVIEW_STATE_STOPPED:
		p.line(p.out, at, "", "[preview] stopped")
	}
}

// bootTimingSummary is the one line that says how long a boot took and
// which phases took the time.
func bootTimingSummary(bt *v1.BootTiming) string {
	kind := boottime.KindStart
	switch bt.Kind {
	case v1.BootKind_BOOT_KIND_SNAPSHOT_RESUME:
		kind = boottime.KindSnapshotResume
	case v1.BootKind_BOOT_KIND_COLD_RESUME:
		kind = boottime.KindColdResume
	}
	phases := make([]boottime.Phase, 0, len(bt.Phases))
	for _, ph := range bt.Phases {
		phases = append(phases, boottime.Phase{Name: ph.Name, Duration: time.Duration(ph.DurationMs) * time.Millisecond})
	}
	return boottime.Summary(kind, time.Duration(bt.TotalMs)*time.Millisecond, phases)
}

// printBudget renders a change in the budget of an interactive session. A
// budget that stops work goes to stderr and says how to continue.
func (p *Printer) printBudget(b *v1.BudgetEvent, at time.Time) {
	switch b.Kind {
	case v1.BudgetEventKind_BUDGET_EVENT_KIND_REACHED:
		next := fmt.Sprintf("raise it with /budget or 'kvarn chat budget', up to $%.2f", b.CeilingUsd)
		if b.CeilingUsd <= b.LimitUsd {
			next = fmt.Sprintf("it is at its ceiling of $%.2f; submit or end the session", b.CeilingUsd)
		}
		p.line(p.errOut, at, "", "[budget] reached: $%.2f of $%.2f spent; %s", b.SpentUsd, b.LimitUsd, next)
	case v1.BudgetEventKind_BUDGET_EVENT_KIND_RAISED:
		p.line(p.out, at, "", "[budget] raised from $%.2f to $%.2f (ceiling $%.2f), $%.2f spent",
			b.PreviousLimitUsd, b.LimitUsd, b.CeilingUsd, b.SpentUsd)
	case v1.BudgetEventKind_BUDGET_EVENT_KIND_TURN_CAP_REACHED:
		p.line(p.errOut, at, "", "[budget] turn %d reached the turn cap: $%.2f of $%.2f; the next message starts a new turn",
			b.Turn, b.TurnSpentUsd, b.TurnLimitUsd)
	}
}

// printUserMessage renders a message a user sent to an interactive session.
// Each line of the text gets its own prefix, so a multi-line message stays
// readable between the lines of the agent's work.
func (p *Printer) printUserMessage(msg *v1.UserMessage, at time.Time) {
	for line := range strings.SplitSeq(strings.TrimRight(msg.Text, "\n"), "\n") {
		p.line(p.out, at, "", "[user] %s", line)
	}
	for _, a := range msg.Attachments {
		p.line(p.out, at, "", "[user] attached %s (%d bytes)", a.Name, a.Size)
	}
}

// printInputRequested renders the agent's question. The question itself has
// no time in front of it, like the final answer, so it can be copied as it is.
// The choices are numbered so a person can answer with the number or the text.
func (p *Printer) printInputRequested(in *v1.InputRequested, at time.Time) {
	p.line(p.out, at, "", "[input] the agent asks:")
	fmt.Fprintln(p.out, in.Question)
	for i, choice := range in.Choices {
		fmt.Fprintf(p.out, "  %d. %s\n", i+1, choice)
	}
}

// printSessionTurn renders the start or the end of one turn of an interactive
// session. A turn that failed or was interrupted goes to stderr with the
// reason.
func (p *Printer) printSessionTurn(turn *v1.Turn, at time.Time) {
	label := fmt.Sprintf("[turn %d]", turn.Turn)
	switch turn.Phase {
	case v1.TurnPhase_TURN_PHASE_STARTED:
		p.line(p.out, at, "", "%s started", label)
	case v1.TurnPhase_TURN_PHASE_ENDED:
		switch turn.Outcome {
		case v1.TurnOutcome_TURN_OUTCOME_REPLY:
			p.line(p.out, at, "", "%s ended, waiting for a message", label)
		case v1.TurnOutcome_TURN_OUTCOME_INPUT_REQUESTED:
			p.line(p.out, at, "", "%s ended, waiting for an answer", label)
		case v1.TurnOutcome_TURN_OUTCOME_INTERRUPTED:
			p.line(p.errOut, at, "", "%s interrupted%s", label, reason(turn.Error))
		case v1.TurnOutcome_TURN_OUTCOME_FAILED:
			p.line(p.errOut, at, "", "%s failed%s", label, reason(turn.Error))
		case v1.TurnOutcome_TURN_OUTCOME_BUDGET_REACHED:
			p.line(p.errOut, at, "", "%s stopped at its budget%s", label, reason(turn.Error))
		default:
			p.line(p.out, at, "", "%s ended", label)
		}
	}
}

// printLifecycle renders a completed suspend or resume and says how it was
// done, because a resume from a memory snapshot keeps the agent's processes
// and a cold one does not.
func (p *Printer) printLifecycle(lc *v1.SessionLifecycle, at time.Time) {
	took := roundDuration(time.Duration(lc.DurationMs) * time.Millisecond)
	var what, how string
	switch lc.Phase {
	case v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_SUSPENDED:
		what = "suspended"
		how = "checkpoint only"
		if lc.Method == v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_MEMORY_SNAPSHOT {
			how = "memory snapshot"
		}
	case v1.SessionLifecyclePhase_SESSION_LIFECYCLE_PHASE_RESUMED:
		what = "resumed"
		how = "cold boot from checkpoint"
		if lc.Method == v1.SessionLifecycleMethod_SESSION_LIFECYCLE_METHOD_MEMORY_SNAPSHOT {
			how = "memory snapshot"
		}
	default:
		return
	}
	text := fmt.Sprintf("[vm] %s (%s) in %s", what, how, took)
	if lc.Reason != "" {
		text += ", " + lc.Reason
	}
	p.line(p.out, at, "", "%s", text)
	if lc.Error != "" {
		p.line(p.errOut, at, "", "[vm] memory snapshot not used: %s", firstLine(lc.Error))
	}
}

// reason renders an optional error as a suffix for a status line.
func reason(err string) string {
	if err == "" {
		return ""
	}
	return ": " + firstLine(err)
}

// shortCommit abbreviates a commit SHA the way git does in its own output.
func shortCommit(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func pluralFiles(n int32) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// line writes one rendered line: the time, the indent of the agent it belongs
// to, then the text.
func (p *Printer) line(w io.Writer, at time.Time, agentID string, format string, args ...any) {
	indent := ""
	if agentID != "" {
		indent = subAgentIndent
	}
	fmt.Fprintf(w, "%s%s%s\n", p.stamp(at), indent, fmt.Sprintf(format, args...))
}

// subAgentIndent sets a sub-agent's lines apart from the parent's.
const subAgentIndent = "  "

// stamp renders the time an event happened as the start of its line. An event
// without a time gets blanks of the same width, so the text after it still
// lines up with the rest.
func (p *Printer) stamp(at time.Time) string {
	if at.IsZero() {
		return strings.Repeat(" ", len(stampLayout)+1)
	}
	return at.In(p.loc).Format(stampLayout) + " "
}

const stampLayout = "15:04:05"

// toolArguments renders a parent tool call's arguments. A spawn_agent call is
// shown as the sub-agent and the reason for it: the prompt can run to many
// lines, and the sub-agent's own lines show what it does with it.
func toolArguments(toolID, argumentsJSON string) string {
	if toolID != "spawn_agent" {
		return argumentsJSON
	}
	var args struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(argumentsJSON), &args); err != nil || args.Name == "" {
		return argumentsJSON
	}
	if args.Description == "" {
		return args.Name
	}
	return fmt.Sprintf("%s %q", args.Name, args.Description)
}

// printTurn renders one phase of a model call. Read together, the three lines
// say where the time went: waiting for the provider, producing output, and
// then — until the next turn opens — running tools.
func (p *Printer) printTurn(turn *v1.AgentTurn, at time.Time) {
	label := turnLabel(turn.AgentId, turn.Step)
	switch turn.Phase {
	case v1.AgentTurnPhase_AGENT_TURN_PHASE_STARTED:
		if !at.IsZero() {
			p.turnStart[turn.AgentId] = at
		}
		model := turn.Model
		if model == "" {
			model = "the model"
		}
		p.line(p.out, at, turn.AgentId, "%s calling %s", label, model)
	case v1.AgentTurnPhase_AGENT_TURN_PHASE_RESPONDING:
		p.line(p.out, at, turn.AgentId, "%s responding%s", label, p.since(turn.AgentId, at))
	case v1.AgentTurnPhase_AGENT_TURN_PHASE_ENDED:
		p.line(p.out, at, turn.AgentId, "%s done%s", label, p.since(turn.AgentId, at))
		delete(p.turnStart, turn.AgentId)
	}
}

func (p *Printer) printRetry(retry *v1.AgentRetry, at time.Time) {
	label := turnLabel(retry.AgentId, retry.Step)
	status := ""
	if retry.StatusCode != 0 {
		status = fmt.Sprintf(" %d", retry.StatusCode)
	}
	provider := retry.Provider
	if provider == "" {
		provider = "the provider"
	}
	p.line(p.errOut, at, retry.AgentId, "%s attempt %d/%d failed (%s%s), retrying in %s",
		label, retry.Attempt, retry.MaxAttempts, provider, status,
		roundDuration(time.Duration(retry.DelayMs)*time.Millisecond))
}

// printSubAgent renders the start or the end of a sub-agent run. The end line
// is the one a person waits for: it says which run the parent no longer waits
// on.
func (p *Printer) printSubAgent(sa *v1.SubAgent, at time.Time) {
	label := fmt.Sprintf("[%s]", sa.AgentId)
	switch sa.Phase {
	case v1.SubAgentPhase_SUB_AGENT_PHASE_STARTED:
		if sa.Description == "" {
			p.line(p.out, at, sa.AgentId, "%s started", label)
		} else {
			p.line(p.out, at, sa.AgentId, "%s started: %s", label, sa.Description)
		}
	case v1.SubAgentPhase_SUB_AGENT_PHASE_FINISHED:
		took := fmt.Sprintf("after %s, %s",
			roundDuration(time.Duration(sa.DurationMs)*time.Millisecond), pluralSteps(sa.Steps))
		if sa.Error != "" {
			p.line(p.errOut, at, sa.AgentId, "%s failed %s: %s", label, took, firstLine(sa.Error))
		} else {
			p.line(p.out, at, sa.AgentId, "%s finished %s", label, took)
		}
	}
}

func pluralSteps(n int32) string {
	if n == 1 {
		return "1 step"
	}
	return fmt.Sprintf("%d steps", n)
}

// firstLine returns the first non-empty line of s, trimmed. An error can carry
// a whole response body, and one line is enough to say what went wrong.
func firstLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

// since renders how long the current turn has run, or nothing when either end
// of the measurement is missing.
func (p *Printer) since(agentID string, at time.Time) string {
	start, ok := p.turnStart[agentID]
	if !ok || at.IsZero() {
		return ""
	}
	return " after " + roundDuration(at.Sub(start)).String()
}

// turnLabel prefixes a line with the agent and the model call it belongs to. A
// step of 0 marks a call outside the agent loop, such as the closing summary.
func turnLabel(agentID string, step int32) string {
	prefix := "[llm]"
	if agentID != "" {
		prefix = fmt.Sprintf("[llm:%s]", agentID)
	}
	if step <= 0 {
		return prefix + " summary:"
	}
	return fmt.Sprintf("%s step %d:", prefix, step)
}

// roundDuration trims a duration to something a person reads at a glance.
func roundDuration(d time.Duration) time.Duration {
	if d < time.Second {
		return d.Round(time.Millisecond)
	}
	return d.Round(100 * time.Millisecond)
}

// updateTime returns when the event happened, or the zero time when the server
// did not say.
func updateTime(update *v1.SessionUpdate) time.Time {
	if update.Timestamp == nil {
		return time.Time{}
	}
	return update.Timestamp.AsTime()
}
