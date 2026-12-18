package coding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	llms "github.com/aholstenson/llms-go"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/attachment"
)

var (
	_ agent.InteractiveAgent        = (*CodingAgent)(nil)
	_ agent.InteractiveConversation = (*codingConversation)(nil)
)

// Notices start the first message of the turn after a turn that did not end
// on its own. Without one the agent cannot tell that its last step was cut
// off, and it would trust a workspace that a stopped command left half done.
const (
	interruptedNotice = "[The user interrupted your previous turn before it finished. " +
		"A command or edit you started may not have completed; check the state of the workspace before you continue.]"
	failedNotice = "[Your previous turn stopped because of an error before it finished. " +
		"A command or edit you started may not have completed; check the state of the workspace before you continue.]"
	restartNotice = "[Your previous turn stopped before it finished because the service restarted. " +
		"A command or edit you started may not have completed; check the state of the workspace before you continue.]"
)

// interruptedToolResult is the result a tool call gets when its turn stopped
// before the call returned. Every provider refuses a transcript with a tool
// call that has no result, so the call gets this one.
const interruptedToolResult = "The turn was interrupted before this call finished. Its effects, if any, are unknown; check before you rely on them."

// interactiveSummaryNote opens the summary request of an interactive
// conversation. Its transcript holds questions, answers and changes of
// direction, and a pull request describes where the work ended up, not how
// the conversation got there.
const interactiveSummaryNote = "This conversation can hold several requests, answers and changes of direction. " +
	"Describe the change as it stands in the workspace now, as one coherent change. " +
	"Leave out the conversation itself: questions, answers, interruptions and approaches that were dropped."

// interactiveState is the turn bookkeeping of an interactive conversation. mu
// guards every field. The session itself is touched only by the goroutine
// that runs the turn, so the fields here are what other goroutines may read.
type interactiveState struct {
	mu sync.Mutex
	// running is set from the start of RunTurn until it returns.
	running bool
	// accepting is set while Enqueue and Interrupt act on the running turn.
	// It is cleared, under mu, at the moment the turn decides to end with an
	// empty queue, so a message never lands in a turn that is already over.
	accepting   bool
	interrupted bool
	cancel      context.CancelFunc
	queue       []agent.UserMessage
	// boundary is the transcript at the last point where it was valid:
	// after the turn's first message, after an injection, after each step.
	// ExportState returns it while a turn runs.
	boundary []*llms.Message
	// requests are the texts of the user's messages, in order. A prompt check
	// judges the work against them, because no single message is the task.
	requests []string
	// notice opens the first message of the next turn.
	notice string
	turns  int
	opts   agent.InteractiveOptions
}

// StartInteractive opens a conversation with an empty transcript.
func (a *CodingAgent) StartInteractive(ctx context.Context, agentCtx *agent.Context, opts agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	c, err := a.open(ctx, agentCtx, true)
	if err != nil {
		return nil, err
	}
	c.interactive.opts = opts
	return c, nil
}

// RestoreInteractive opens a conversation from a state ExportState returned.
func (a *CodingAgent) RestoreInteractive(ctx context.Context, agentCtx *agent.Context, state []byte, opts agent.InteractiveOptions) (agent.InteractiveConversation, error) {
	// Decoded before the models are resolved, so a bad state fails at once.
	st, err := decodeState(state)
	if err != nil {
		return nil, err
	}
	c, err := a.open(ctx, agentCtx, true)
	if err != nil {
		return nil, err
	}
	c.applyState(st)
	c.interactive.opts = opts
	return c, nil
}

// PlanPromptAttachments decides which files go into a turn's message, against
// the model this conversation runs on.
func (c *codingConversation) PlanPromptAttachments(_ context.Context, candidates []attachment.File) ([]attachment.File, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	return planPromptAttachments(c.parent(), candidates)
}

// transcript returns the conversation's messages so far.
func (c *codingConversation) transcript() []*llms.Message {
	if c.sess == nil {
		return slices.Clone(c.history)
	}
	return c.sess.Messages()
}

// userMessage renders a message from the user, with notice in front of its
// text when there is one.
func userMessage(notice string, msg agent.UserMessage) *llms.Message {
	text := msg.Text
	if notice != "" {
		if text != "" {
			text = notice + "\n\n" + text
		} else {
			text = notice
		}
	}
	return firstMessage(text, msg.Attachments)
}

// Enqueue gives msg to the running turn before its next step.
func (c *codingConversation) Enqueue(msg agent.UserMessage) bool {
	st := c.interactive
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.accepting {
		return false
	}
	st.queue = append(st.queue, msg)
	return true
}

// Interrupt stops the running turn.
func (c *codingConversation) Interrupt() bool {
	st := c.interactive
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.accepting || st.cancel == nil {
		return false
	}
	st.interrupted = true
	st.cancel()
	return true
}

func (st *interactiveState) wasInterrupted() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.interrupted
}

func (st *interactiveState) setBoundary(msgs []*llms.Message) {
	st.mu.Lock()
	st.boundary = msgs
	st.mu.Unlock()
}

// takeQueue removes and returns the queued messages, and records their text
// as requests: once taken, they are part of the conversation.
func (st *interactiveState) takeQueue() []agent.UserMessage {
	st.mu.Lock()
	defer st.mu.Unlock()
	q := st.queue
	st.queue = nil
	for _, m := range q {
		st.requests = append(st.requests, m.Text)
	}
	return q
}

// closeIfIdle stops the turn from accepting messages when none is waiting,
// and reports whether it did. The check and the close are one step under the
// lock, so Enqueue either lands in the turn or is told to start a new one.
func (st *interactiveState) closeIfIdle() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.queue) > 0 {
		return false
	}
	st.accepting = false
	return true
}

// injectQueued hands the queued messages to the live session, which sends
// them as user messages before its next model call.
func (c *codingConversation) injectQueued() {
	st := c.interactive
	queued := st.takeQueue()
	if len(queued) == 0 {
		return
	}
	msgs := make([]*llms.Message, 0, len(queued))
	for _, m := range queued {
		msgs = append(msgs, userMessage("", m))
	}
	c.sess.Inject(msgs...)
	st.setBoundary(c.sess.Messages())
}

// RunTurn runs one turn that starts with msg.
func (c *codingConversation) RunTurn(ctx context.Context, msg agent.UserMessage) (*agent.TurnResult, error) {
	st := c.interactive
	if st == nil {
		return nil, errors.New("not an interactive conversation")
	}

	st.mu.Lock()
	if st.running {
		st.mu.Unlock()
		return nil, agent.ErrTurnRunning
	}
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	st.running, st.accepting, st.interrupted, st.cancel = true, true, false, cancel
	st.turns++
	turn := st.turns
	notice := st.notice
	st.notice = ""
	st.requests = append(st.requests, msg.Text)
	st.mu.Unlock()

	if c.agentCtx.Cost != nil {
		turnCtx = llms.WithMetrics(turnCtx, c.agentCtx.Cost.Recorder())
	}
	if c.toolkit != nil {
		c.toolkit.beginTurn()
	}

	// Every turn runs on a new session seeded with the whole transcript: a
	// session that ended never makes another model call, and a new one gives
	// the turn a full step budget.
	seed := append(c.transcript(), userMessage(notice, msg))
	sess, err := c.start(turnCtx, seed...)
	if err != nil {
		return c.stopTurn(turn, 0, seed, err)
	}
	c.sess, c.history = sess, nil
	st.setBoundary(sess.Messages())

	// Recovery is per turn: a long conversation should not run out of
	// content-filter steers because of a block many turns ago.
	var blocks blockRecovery
	var interrupts interruptRecovery
	reminded := false
	steps := 0
	lastText := ""
	for {
		c.injectQueued()
		info, done, err := c.sess.Step(turnCtx)
		if err != nil {
			if st.wasInterrupted() {
				return c.stopTurn(turn, steps, c.sess.Messages(), nil)
			}
			if c.agentCtx.Cost != nil {
				c.agentCtx.Cost.CheckBudget()
			}
			failedStep := info.Step + 1
			if llms.IsContentPolicy(err) {
				err = c.recoverFromBlock(turnCtx, &blocks, c.sess, failedStep, err)
			} else {
				err = c.recoverFromInterrupt(turnCtx, &interrupts, failedStep, err)
			}
			if err != nil {
				return c.stopTurn(turn, steps, c.sess.Messages(), err)
			}
			continue
		}
		steps++
		blocks.stepped()
		interrupts.stepped()
		if info.Output.Text != "" {
			lastText = info.Output.Text
		}
		st.setBoundary(c.sess.Messages())
		c.checkpoint(agent.StateStep, turn, steps)

		if st.wasInterrupted() {
			return c.stopTurn(turn, steps, c.sess.Messages(), nil)
		}

		var question *agent.Question
		if c.toolkit != nil && c.toolkit.ask != nil {
			question = c.toolkit.ask.take()
		}
		if question == nil && !done {
			continue
		}
		// The turn would end here. Work that is not committed gets one
		// reminder, which keeps the turn going for the commits.
		if question == nil && !reminded {
			ok, err := c.remindToCommit(turnCtx)
			if st.wasInterrupted() {
				return c.stopTurn(turn, steps, c.sess.Messages(), nil)
			}
			if err != nil {
				return c.stopTurn(turn, steps, c.sess.Messages(), err)
			}
			if ok {
				reminded = true
				continue
			}
		}
		// A message that arrived in the meantime keeps the turn going, since
		// the user is still talking to the agent.
		if !st.closeIfIdle() {
			if done {
				sess, err := c.start(turnCtx, c.sess.Messages()...)
				if err != nil {
					return c.stopTurn(turn, steps, c.sess.Messages(), err)
				}
				c.sess = sess
			}
			continue
		}

		if question != nil {
			return c.endTurn(turn, steps, &agent.TurnResult{
				Outcome:  agent.OutcomeInputRequested,
				Text:     lastText,
				Question: question,
				Steps:    steps,
			}, nil)
		}
		break
	}
	if c.agentCtx.Cost != nil {
		c.agentCtx.Cost.CheckBudget()
	}

	result, err := c.sess.Result()
	if err != nil {
		var maxSteps *llms.MaxStepsError
		var refusal *llms.RefusalError
		switch {
		case errors.As(err, &maxSteps):
			return c.endTurn(turn, steps, &agent.TurnResult{
				Outcome: agent.OutcomeStepLimit,
				Text:    lastText,
				Steps:   steps,
			}, nil)
		case errors.As(err, &refusal):
			err = refusalError(err)
		}
		return c.stopTurn(turn, steps, c.sess.Messages(), err)
	}
	text := lastText
	if tr, ok := result.(llms.TextResult); ok {
		text = tr.Text
	}
	return c.endTurn(turn, steps, &agent.TurnResult{
		Outcome: agent.OutcomeReply,
		Text:    text,
		Steps:   steps,
	}, nil)
}

// remindToCommit gives the agent a commit reminder when a chat turn or a
// batch run would end with a reply and the workspace has changes or a merge
// that are not committed: CommitReminder in a chat, RunCommitReminder in a
// batch run. It reports whether it did, so that the turn or the run goes on.
// The reminder continues the same way a queued message does: a finished
// session makes no more model calls, so a new session takes the transcript
// and the reminder.
//
// A failed status check never fails the turn or the run. The work is not
// lost, because the host commits what is left when it delivers.
func (c *codingConversation) remindToCommit(ctx context.Context) (bool, error) {
	if !c.commits() {
		return false, nil
	}
	// A session that ran out of steps or was refused does not end with a
	// reply.
	if _, err := c.sess.Result(); err != nil {
		return false, nil
	}
	// A waiting message keeps the turn going without the reminder. The
	// reminder comes when the turn would end after it.
	if c.interactive != nil && !c.interactive.queueEmpty() {
		return false, nil
	}
	status, merging, err := c.workspaceStatus(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("could not read the workspace status for the commit reminder", "error", err)
		}
		return false, nil
	}
	if strings.TrimSpace(status) == "" && !merging {
		return false, nil
	}
	sess, err := c.start(ctx, c.sess.Messages()...)
	if err != nil {
		return false, err
	}
	c.sess = sess
	if c.interactive == nil {
		c.sess.Inject(llms.NewMessage(llms.RoleUser, llms.NewTextPart(RunCommitReminder(status, merging))))
		return true, nil
	}
	c.sess.Inject(llms.NewMessage(llms.RoleUser, llms.NewTextPart(CommitReminder(status, merging))))
	c.interactive.setBoundary(c.sess.Messages())
	return true, nil
}

func (st *interactiveState) queueEmpty() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.queue) == 0
}

// stopTurn ends a turn that did not end on its own: Interrupt stopped it, or
// it failed. msgs is the transcript as the session left it. It can end with a
// tool call whose result never came, so the transcript is repaired before
// anything else reads it. Messages still in the queue become part of the
// transcript, so nothing the user sent is lost. A nil err means an
// interrupt.
func (c *codingConversation) stopTurn(turn, steps int, msgs []*llms.Message, err error) (*agent.TurnResult, error) {
	st := c.interactive
	c.resetParentStream()

	msgs = repairTranscript(msgs, interruptedToolResult)
	st.mu.Lock()
	st.accepting = false
	for _, m := range st.queue {
		msgs = append(msgs, userMessage("", m))
		st.requests = append(st.requests, m.Text)
	}
	st.queue = nil
	if err == nil || st.interrupted {
		st.notice = interruptedNotice
	} else {
		st.notice = failedNotice
	}
	interrupted := st.interrupted
	st.boundary = msgs
	st.mu.Unlock()
	c.sess, c.history = nil, msgs

	if interrupted {
		return c.endTurn(turn, steps, &agent.TurnResult{Outcome: agent.OutcomeInterrupted, Steps: steps}, nil)
	}
	return c.endTurn(turn, steps, nil, err)
}

// endTurn saves the final checkpoint of a turn and lets the next one start.
func (c *codingConversation) endTurn(turn, steps int, result *agent.TurnResult, err error) (*agent.TurnResult, error) {
	st := c.interactive
	st.mu.Lock()
	st.accepting = false
	if c.sess != nil {
		st.boundary = c.sess.Messages()
	}
	st.mu.Unlock()

	c.checkpoint(agent.StateTurnEnd, turn, steps)

	st.mu.Lock()
	st.running = false
	st.cancel = nil
	st.mu.Unlock()
	return result, err
}

// checkpoint hands the current state to the caller's OnState hook.
func (c *codingConversation) checkpoint(reason agent.StateReason, turn, steps int) {
	opts := c.interactive.opts
	if opts.OnState == nil || (reason == agent.StateStep && !opts.EveryStep) {
		return
	}
	data, err := c.ExportState()
	if err != nil {
		slog.Warn("could not export the conversation state", "reason", reason, "turn", turn, "error", err)
		return
	}
	opts.OnState(agent.StateCheckpoint{Reason: reason, Turn: turn, Step: steps, State: data})
}

// resetParentStream drops the text the parent loop streamed in a model call
// that was stopped. That call never reaches its end event, so without this
// its text would open the reply of the next turn.
func (c *codingConversation) resetParentStream() {
	c.streamMu.Lock()
	defer c.streamMu.Unlock()
	if buf := c.textBufs[""]; buf != nil {
		buf.Reset()
	}
	if t, ok := c.turns[""]; ok {
		t.responded = false
	}
}

// runAsTurn serves Run on an interactive conversation, which a caller that
// knows only the autonomous interface uses, for example to feed a failed
// validation back. An empty followup is the first Run of a conversation and
// sends the task from the context.
func (c *codingConversation) runAsTurn(ctx context.Context, followup string) (string, error) {
	msg := agent.UserMessage{Text: followup}
	if followup == "" {
		if len(c.transcript()) > 0 {
			return "", errors.New("an empty followup is only valid on the first turn")
		}
		msg = agent.UserMessage{Text: c.agentCtx.Prompt, Attachments: c.agentCtx.PromptAttachments}
	}
	res, err := c.RunTurn(ctx, msg)
	if err != nil {
		return "", err
	}
	if res.Question == nil {
		return res.Text, nil
	}
	q := res.Question.Text
	if len(res.Question.Choices) > 0 {
		q += "\n- " + strings.Join(res.Question.Choices, "\n- ")
	}
	if res.Text == "" {
		return q, nil
	}
	return res.Text + "\n\n" + q, nil
}

// checkTask is the task a prompt check judges the work against. In an
// interactive conversation it is every message the user sent, because the
// task is what the conversation settled on rather than its first message.
func (c *codingConversation) checkTask() string {
	st := c.interactive
	if st == nil {
		return c.agentCtx.Prompt
	}
	st.mu.Lock()
	requests := slices.Clone(st.requests)
	st.mu.Unlock()
	var nonEmpty []string
	for _, r := range requests {
		if r = strings.TrimSpace(r); r != "" {
			nonEmpty = append(nonEmpty, r)
		}
	}
	switch len(nonEmpty) {
	case 0:
		return c.agentCtx.Prompt
	case 1:
		return nonEmpty[0]
	}
	var sb strings.Builder
	sb.WriteString("The user asked for the work in a conversation. Their messages, in order; a later message wins where they conflict:\n")
	for i, r := range nonEmpty {
		fmt.Fprintf(&sb, "\n--- Message %d ---\n%s\n", i+1, r)
	}
	return sb.String()
}

// beginTurn clears what the toolkit keeps from the previous turn. A question
// left over from a turn that stopped must not end the next one.
func (t *CodingToolkit) beginTurn() {
	if t.ask != nil {
		t.ask.take()
	}
}
