package agent

import (
	"context"
	"errors"

	"github.com/aholstenson/kvarn/internal/attachment"
)

// ErrTurnRunning is returned by RunTurn while another turn of the same
// conversation is still in progress. A conversation runs one turn at a time,
// because each turn continues the transcript the previous one left.
var ErrTurnRunning = errors.New("a turn of this conversation is already running")

// InteractiveMode is implemented by a Mode whose runs are conversations with a
// user. Such a mode writes changes but never delivers them on its own: the
// caller delivers only when the user asks for it.
type InteractiveMode interface {
	Interactive() bool
}

// IsInteractive reports whether m is a mode for conversations with a user.
func IsInteractive(m Mode) bool {
	im, ok := m.(InteractiveMode)
	return ok && im.Interactive()
}

// InteractiveAgent is implemented by an agent that can hold a conversation
// with a user across many turns and across processes.
type InteractiveAgent interface {
	// StartInteractive opens a conversation with an empty transcript. It
	// makes no model call: the first RunTurn carries the first message.
	// agentCtx.Prompt is not sent; it is only the fallback description of
	// the task for checks that need one before any turn has run.
	StartInteractive(ctx context.Context, agentCtx *Context, opts InteractiveOptions) (InteractiveConversation, error)
	// RestoreInteractive opens a conversation from the bytes ExportState
	// returned, possibly in another process. agentCtx describes the new
	// process: its runner, its cost tracker and its progress callback. The
	// next RunTurn continues the restored transcript.
	RestoreInteractive(ctx context.Context, agentCtx *Context, state []byte, opts InteractiveOptions) (InteractiveConversation, error)
}

// InteractiveOptions configures an interactive conversation.
type InteractiveOptions struct {
	// OnState receives the conversation state at the end of every turn, and
	// after every completed step when EveryStep is set. It runs on the turn's
	// goroutine and the turn waits for it, so it should only store the bytes.
	// A state taken after a step, while the turn still runs, restores as a
	// turn that was cut short: the next turn tells the agent so.
	OnState   func(StateCheckpoint)
	EveryStep bool
}

// StateReason says why a StateCheckpoint was taken.
type StateReason string

const (
	// StateStep is a checkpoint after a completed step of a running turn.
	StateStep StateReason = "step"
	// StateTurnEnd is a checkpoint after a turn ended, whatever its outcome.
	StateTurnEnd StateReason = "turn_end"
)

// StateCheckpoint is one save point of an interactive conversation.
type StateCheckpoint struct {
	Reason StateReason
	// Turn is the 1-based number of the turn the checkpoint belongs to.
	Turn int
	// Step is the number of steps the turn completed so far.
	Step int
	// State is what ExportState would return at this point.
	State []byte
}

// UserMessage is one message from the user of an interactive conversation.
type UserMessage struct {
	Text string
	// Attachments are the files that go into the message itself, as
	// PromptAttachmentPlanner chose them. Text already lists every file the
	// message brings, including the ones that only went into the guest.
	Attachments []attachment.File
}

// TurnOutcome says how a turn of an interactive conversation ended.
type TurnOutcome string

const (
	// OutcomeReply is a turn the agent ended with a reply: it reports what it
	// did and waits for the next message.
	OutcomeReply TurnOutcome = "reply"
	// OutcomeInputRequested is a turn the agent ended with a question for the
	// user.
	OutcomeInputRequested TurnOutcome = "input_requested"
	// OutcomeInterrupted is a turn stopped by Interrupt. The transcript is
	// valid, and the next turn tells the agent about the interruption.
	OutcomeInterrupted TurnOutcome = "interrupted"
	// OutcomeStepLimit is a turn that used its whole step budget before the
	// agent ended it. The next turn gets a full budget again.
	OutcomeStepLimit TurnOutcome = "step_limit"
)

// Question is what the agent asks the user when it ends a turn for input.
type Question struct {
	Text string
	// Choices are suggested answers. Empty means a free-form answer. The user
	// can always answer with something else.
	Choices []string
}

// TurnResult is the outcome of one turn.
type TurnResult struct {
	Outcome TurnOutcome
	// Text is the agent's last written text in the turn: the reply, or the
	// text it wrote together with its question. It can be empty.
	Text string
	// Question is set when Outcome is OutcomeInputRequested.
	Question *Question
	// Steps is how many model calls of the turn completed.
	Steps int
}

// InteractiveConversation is a conversation with a user, driven one turn at a
// time. Summarize, ValidatePrompt and RevisePullRequest work on the whole
// transcript, so they serve a submit at any point between turns. Run starts a
// turn from followup text and returns its text; RunTurn gives the full
// outcome.
type InteractiveConversation interface {
	Conversation
	PromptAttachmentPlanner

	// RunTurn runs one turn that starts with msg and returns when the agent
	// stops. Messages queued with Enqueue during the turn are given to the
	// agent between its steps, and the turn does not end while one is
	// waiting. An error leaves the conversation usable: the transcript keeps
	// every completed step and has no tool call without a result.
	RunTurn(ctx context.Context, msg UserMessage) (*TurnResult, error)

	// Enqueue gives msg to the running turn, before its next step. It
	// returns false when no turn accepts messages, because none runs or the
	// running one is already ending; the caller then starts a new turn with
	// msg after the current RunTurn returns. Safe from any goroutine.
	Enqueue(msg UserMessage) bool

	// Interrupt stops the running turn as soon as possible. A model call is
	// abandoned, and a tool call that has not finished gets a result that
	// says it was interrupted. RunTurn then returns OutcomeInterrupted.
	// Returns false when no turn could be interrupted. Safe from any
	// goroutine.
	Interrupt() bool

	// ExportState returns the conversation state in a versioned format that
	// RestoreInteractive reads. During a turn it returns the state after the
	// last completed step. Safe from any goroutine.
	ExportState() ([]byte, error)
}
