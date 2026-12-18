package session

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/aholstenson/kvarn/internal/agent/cost"
	"github.com/aholstenson/kvarn/internal/attachment"
)

// State represents the current phase of a session.
type State string

const (
	// StatePending is the durable backlog: the submission has been accepted and
	// persisted, but no orchestrator goroutine owns it yet. It is the only state
	// a job can be in without a run behind it, which is what lets the backlog
	// outlive the process that took the request.
	StatePending                State = "pending"
	StateQueued                 State = "queued"
	StateCloning                State = "cloning"
	StateProvisioning           State = "provisioning"
	StateTransferring           State = "transferring"
	StateInstallingDependencies State = "installing_dependencies"
	StateSetup                  State = "setup"
	StateRunning                State = "running"
	StateValidating             State = "validating"
	StateSubmitting             State = "submitting"
	StateCompleted              State = "completed"
	StateFailed                 State = "failed"
	// StateCancelled marks a run stopped on request. It is kept apart from
	// StateFailed so a deliberate stop does not read as a broken job.
	StateCancelled State = "cancelled"
)

// The states only an interactive session reaches. None of them is terminal.
const (
	// StateAwaitingInput is an interactive session between turns: the VM is
	// live and the agent waits for the next user message. A turn that ends with
	// a reply and one that ends with a question both land here.
	StateAwaitingInput State = "awaiting_input"
	// StateSuspending is an interactive session that is saving its VM to disk
	// and giving back its capacity.
	StateSuspending State = "suspending"
	// StateSuspended is an interactive session with no VM and no scheduler
	// lease. Its work is on the host: the checkpoint commit always, and a
	// memory snapshot when one could be saved. A session in this state costs
	// nothing but disk until somebody resumes it.
	StateSuspended State = "suspended"
	// StateResuming is an interactive session that is getting a VM back, from
	// its memory snapshot or, when that is not possible, by a cold boot from
	// its checkpoint commit.
	StateResuming State = "resuming"
)

// allStates is every state a session can be in, in lifecycle order. It backs
// States and ParseState, so a caller that filters on a state — the queue RPCs,
// the CLI that renders their help — validates against the same set the runtime
// moves through, with no second list to keep aligned.
var allStates = []State{
	StatePending,
	StateQueued,
	StateCloning,
	StateProvisioning,
	StateTransferring,
	StateInstallingDependencies,
	StateSetup,
	StateRunning,
	StateAwaitingInput,
	StateSuspending,
	StateSuspended,
	StateResuming,
	StateValidating,
	StateSubmitting,
	StateCompleted,
	StateFailed,
	StateCancelled,
}

// States returns every known state in lifecycle order.
func States() []State {
	return slices.Clone(allStates)
}

// ParseState resolves a state name, rejecting one that no session can ever be
// in. Filtering on an unknown state is a typo rather than a request for an
// empty result, and saying so is what stops `--state canceled` from reading as
// "nothing is cancelled".
func ParseState(name string) (State, error) {
	st := State(name)
	if !slices.Contains(allStates, st) {
		return "", fmt.Errorf("unknown state %q", name)
	}
	return st, nil
}

// terminalStates is the single source of truth for which states are final:
// IsTerminal answers from it, and stores that need the set in a query build it
// from TerminalStates, so a state added here cannot be missed in one of them.
var terminalStates = []State{StateCompleted, StateFailed, StateCancelled}

// IsTerminal returns true if the state is a final state.
func (s State) IsTerminal() bool {
	return slices.Contains(terminalStates, s)
}

// TerminalStates returns the final states, for stores that filter on them.
func TerminalStates() []State {
	return slices.Clone(terminalStates)
}

// restartableStates are the states a run can be returned to the backlog from
// when the orchestrator restarts underneath it, rather than being failed.
//
// The line is drawn where a run starts producing effects the host cannot take
// back. Everything up to and including setup has done nothing but read: a
// clone, a wait for capacity, a VM boot, a dependency install, a cache restore.
// The VM is gone and its work is worthless, but re-running from the start
// reaches the same place, so a restart during a burst costs latency and nothing
// else.
//
// Past that point it is no longer true. StateRunning and StateValidating have
// spent budget against the job's cost cap and hold agent work that only exists
// in a VM that no longer does, so a silent retry would recharge the cap and
// throw away the reasoning. StateSubmitting is the one that must never come
// back: a push may have landed and a pull request may exist without its URL
// having reached the store, and requeueing would open a second one. A
// submitting session that has a stored Delivery is not failed either: its
// delivery records which steps landed, so it resumes instead.
//
// The interactive states (StateAwaitingInput, StateSuspending, StateSuspended,
// StateResuming) are absent too. Only an interactive session reaches them, and
// an interactive session is never requeued: its transcript and its checkpoint
// commits are the work, so startup reconciliation suspends it instead. See
// Store.ReconcileStartup.
//
// StatePending is deliberately absent. It is where a requeue lands, not
// something to requeue from — a pending session never left the backlog, so
// reconciliation leaves it untouched rather than charging it an attempt for a
// restart it did not participate in.
var restartableStates = []State{
	StateQueued,
	StateCloning,
	StateProvisioning,
	StateTransferring,
	StateInstallingDependencies,
	StateSetup,
}

// IsRestartable reports whether a run left in this state by a dead
// orchestrator can be returned to the backlog instead of being failed.
func (s State) IsRestartable() bool {
	return slices.Contains(restartableStates, s)
}

// RestartableStates returns the states a run can be requeued from, for stores
// that need the set in a query.
func RestartableStates() []State {
	return slices.Clone(restartableStates)
}

// Session tracks the lifecycle of a job execution.
type Session struct {
	ID          string
	ProjectName string
	Prompt      string
	Mode        string
	State       State
	// ModeSpecJSON is the inline mode definition the submission carried, as
	// JSON, or empty when it named a mode instead of defining one. It is opaque
	// here: the orchestrator owns the vocabulary, and the session store's job is
	// to hold what was asked for until the run resolves it.
	ModeSpecJSON string
	// ValidationJSON is the validation steps the submission added to the
	// project's own, as JSON, or empty when it added none. Opaque here for the
	// same reason as ModeSpecJSON.
	ValidationJSON string
	// Result is what the run produced in writing — a read-only mode's final
	// answer, or the summary that became the commit message. Empty until the
	// agent has produced one.
	Result string

	Message        string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Error          string
	PullRequestURL string
	// PRRef identifies the pull request this session works on, in the forge's
	// own format. Set at creation for a continuation and at submission for a
	// fresh job; empty when no PR was opened.
	PRRef string
	// Continuation records that the submission named an existing pull request
	// to work on. PRRef cannot carry this by itself: a fresh job acquires one
	// as soon as it opens its pull request, so by the time a run has finished
	// the two kinds look alike. It is read where that difference decides
	// something — dispatch builds a continuation's context pack from the PR,
	// and a retry resubmits the same kind of run it is retrying.
	Continuation bool
	// HeadBranch is the branch the session's commits land on, BaseBranch the
	// branch the PR targets.
	HeadBranch string
	BaseBranch string
	// ParentSessionID records lineage for a continuation. The parent may
	// already have been pruned by retention; nothing depends on it existing.
	ParentSessionID string
	// Cost is the LLM spend snapshot for the run. Updated on warning, on
	// over-budget cancellation, and once at the end of the run.
	Cost cost.Report

	// KeyID is the API key that submitted the job. It is persisted because a
	// pending session outlives the request that created it, and the dispatcher
	// needs it to attribute the job to a tenant and to re-check that the key is
	// still allowed to run it. Empty when auth is disabled.
	KeyID string
	// Priority ranks this job against others in the backlog, higher first. It
	// is captured at submission from the project's config, so an operator's
	// later edit applies to jobs submitted after the change rather than
	// reshuffling a backlog that has already formed.
	Priority int
	// Attempts counts how many times the job has been dispatched. A run
	// requeued by startup reconciliation carries the count forward, so a job
	// that reliably kills the orchestrator is failed rather than retried
	// forever.
	Attempts int
	// QueuedAt is when the job last entered the backlog. It is distinct from
	// CreatedAt so a requeued job ages from its return to the queue, and it is
	// what the dispatcher's ordering and the backlog age limit both read.
	QueuedAt time.Time
	// IdempotencyKey is the caller-chosen key that claims this submission. It is
	// unique per project among the sessions that carry one, which is what makes
	// a retried StartJob return this session instead of starting a second run.
	// Empty when the caller supplied no key.
	IdempotencyKey string
	// Metadata is the caller's own annotations on the submission — which ticket,
	// which chat message, which upstream run asked for this. Nothing about how a
	// run behaves depends on a key: it is filtered on by exact match, and read by
	// name only where an operator's pull-request template asks for one.
	//
	// Written at creation and never updated, so it stays a record of what was
	// asked for. Nil when the submission carried none.
	Metadata map[string]string
	// Attachments are the files the submission carried. Like Metadata they are
	// written at creation and never updated. Reads return them without their
	// content; AttachmentData returns the bytes.
	Attachments []Attachment
	// PullRequestWritten is the pull request title and body as this session
	// left them, or nil when it wrote neither. A session that opened its pull
	// request sets it, and so does a follow-up that revised one.
	//
	// It is the record that a pull request is kvarn's to revise. A pull
	// request that no session holds this for was opened by somebody else, or
	// by a run whose session has since been pruned, and is left alone.
	PullRequestWritten *PullRequestText
	// Interactive marks a session that lives across many turns of a chat with
	// a user instead of one agent run. It is written at creation and never
	// updated. An interactive session never delivers on its own, can wait in
	// StateAwaitingInput and StateSuspended, and is suspended rather than
	// failed or requeued when the orchestrator restarts.
	Interactive bool
	// BudgetMaxUSD is the session total a client raised an interactive
	// session's budget to, or 0 when nobody raised it and the session runs on
	// the budget its configuration resolves. It replaces only the session
	// total; the turn cap and the ceiling still come from configuration. Only
	// Manager.RaiseBudget changes it, so UpdateSession never writes it.
	BudgetMaxUSD float64
	// PreviewRequest is what the submission of an interactive session asked
	// for its preview. It is written at creation and never updated.
	PreviewRequest PreviewChoice
	// PreviewDecision is whether the interactive session serves a preview:
	// PreviewDefault until its first VM boots, then PreviewOn or PreviewOff
	// for the rest of its life. PreviewLabel is the short label its preview
	// hostnames use, set only with PreviewOn. Only Manager.DecidePreview
	// writes them, so UpdateSession never does.
	PreviewDecision PreviewChoice
	PreviewLabel    string
}

// PullRequestText is the text kvarn last wrote to a pull request, one field at
// a time.
//
// Each field records kvarn's own last write, not what the forge holds now.
// When a person edits the title, a follow-up that revises only the body
// carries the old title forward unchanged, so the title never again matches
// what the forge holds and stays the person's.
type PullRequestText struct {
	Title string `json:"title"`
	// Body is the body exactly as it was sent, footer included, so it can be
	// compared with what the forge returns.
	Body string `json:"body"`
	// Description is Body without the operator's footer. A revision starts
	// from it, because the footer is applied again afterwards and a model
	// shown it would be tempted to copy it.
	Description string `json:"description"`
}

// Attachment is one file a submission carried.
type Attachment struct {
	Name      string              `json:"name"`
	MediaType string              `json:"media_type"`
	Size      int64               `json:"size"`
	SHA256    string              `json:"sha256"`
	Delivery  attachment.Delivery `json:"delivery,omitempty"`
	// Data is the content. It is set only on the session handed to
	// Store.CreateSession, which keeps the bytes apart from the session
	// record, keyed by SHA256. Every read leaves it nil, so a session loaded
	// for a listing does not carry megabytes it will not use.
	Data []byte `json:"-"`
}

// Event represents something that happened to a session.
type Event interface {
	isSessionEvent()
}

// StateChangeEvent carries a full session snapshot after a state/message update.
type StateChangeEvent struct {
	Session *Session
}

func (StateChangeEvent) isSessionEvent() {}

// AgentMessageEvent carries a complete LLM reply (intermediate or final).
type AgentMessageEvent struct {
	SessionID string
	AgentID   string // empty for the parent agent; sub-agent identifier otherwise
	Text      string
	Final     bool
}

func (AgentMessageEvent) isSessionEvent() {}

// AgentToolUseEvent signals that the agent is invoking a tool.
type AgentToolUseEvent struct {
	SessionID     string
	AgentID       string
	ToolID        string
	ArgumentsJSON string
}

func (AgentToolUseEvent) isSessionEvent() {}

// AgentToolResultEvent carries the result of a tool invocation.
type AgentToolResultEvent struct {
	SessionID string
	AgentID   string
	ToolID    string
	Result    string
	IsError   bool
}

func (AgentToolResultEvent) isSessionEvent() {}

// AgentTurnPhase marks where one model call stands in its lifecycle.
type AgentTurnPhase int

const (
	// AgentTurnStarted is the request leaving for the provider.
	AgentTurnStarted AgentTurnPhase = 1
	// AgentTurnResponding is the first token coming back. It is broadcast
	// live-only: it says the wait is over, which recorded history answers with
	// the started/ended pair instead.
	AgentTurnResponding AgentTurnPhase = 2
	// AgentTurnEnded is the model finishing its reply. Tool calls run after it.
	AgentTurnEnded AgentTurnPhase = 3
)

// AgentTurnEvent brackets one model call, so a watcher can tell an agent
// waiting on the model apart from one waiting on a tool. Without it the stream
// falls silent for as long as the model reasons, which reads exactly like a
// stuck tool call.
type AgentTurnEvent struct {
	SessionID string
	AgentID   string // empty for the parent agent; sub-agent identifier otherwise
	Phase     AgentTurnPhase
	// Step is the 1-based model call within this agent's conversation.
	Step int
	// Model is the model that was called, as configured.
	Model string
	// Final is set on AgentTurnEnded when the model ended the run rather than
	// pausing for tools.
	Final bool
}

func (AgentTurnEvent) isSessionEvent() {}

// AgentRetryEvent reports one failed attempt at a model call and the pause
// before the next one. It always falls between the turn's start and its first
// token: a stream is never retried once it has produced output.
type AgentRetryEvent struct {
	SessionID string
	AgentID   string
	// Step is the model call this attempt belongs to.
	Step int
	// Attempt is the 1-based attempt that failed; MaxAttempts is the total the
	// call is allowed.
	Attempt     int
	MaxAttempts int
	// Delay is how long the provider client waits before trying again.
	Delay time.Duration
	// StatusCode is the HTTP status of the failed attempt, 0 when the provider
	// reported none.
	StatusCode int
	Provider   string
	Model      string
	Error      string
}

func (AgentRetryEvent) isSessionEvent() {}

// SubAgentPhase marks where one sub-agent run stands in its lifecycle.
type SubAgentPhase int

const (
	// SubAgentStarted is the run starting its own model loop.
	SubAgentStarted SubAgentPhase = 1
	// SubAgentFinished is the run returning to the parent agent.
	SubAgentFinished SubAgentPhase = 2
)

// SubAgentEvent brackets one sub-agent run. The parent's tool call stays open
// for the whole run, so these two events are what tell a watcher which of
// several parallel runs the parent still waits on.
type SubAgentEvent struct {
	SessionID string
	// AgentID is the identifier every event of this run carries.
	AgentID string
	// Name is the sub-agent type, such as "explore".
	Name string
	// Description is why the parent started the run.
	Description string
	Phase       SubAgentPhase
	Model       string
	// Steps is how many model calls the run made. Set on SubAgentFinished.
	Steps int
	// Duration is how long the run took. Set on SubAgentFinished.
	Duration time.Duration
	// Error is why the run failed. Empty when it returned an answer.
	Error string
}

func (SubAgentEvent) isSessionEvent() {}

// StepPhase indicates which phase a step belongs to.
type StepPhase int

const (
	StepPhaseSetup              StepPhase = 1
	StepPhaseHealthCheck        StepPhase = 2
	StepPhaseValidationRequired StepPhase = 3
	StepPhaseValidationAdvisory StepPhase = 4
)

// StepResultEvent carries the outcome of a single setup/validation step execution.
type StepResultEvent struct {
	SessionID string
	Name      string
	Phase     StepPhase
	ExitCode  int32
	Stdout    string
	Stderr    string
	Passed    bool
	Skipped   bool
}

func (StepResultEvent) isSessionEvent() {}

// StepOutputEvent carries incremental stdout/stderr output from a running step.
type StepOutputEvent struct {
	SessionID string
	Name      string
	Phase     StepPhase
	Stdout    string
	Stderr    string
}

func (StepOutputEvent) isSessionEvent() {}

// VmInfoEvent carries VM hardware/resource information reported by the runner.
type VmInfoEvent struct {
	SessionID   string
	CpuCount    int32
	CpuModel    string
	MemTotalMB  int64
	MemAvailMB  int64
	DiskUsedMB  int64
	DiskTotalMB int64
}

func (VmInfoEvent) isSessionEvent() {}

// TransferProgressEvent carries file transfer progress.
type TransferProgressEvent struct {
	SessionID  string
	BytesSent  int64
	TotalBytes int64
}

func (TransferProgressEvent) isSessionEvent() {}

// DependencyOutputEvent carries stdout/stderr from a dependency installation
// or from a registered tool provisioning itself — one phase as far as a viewer
// is concerned, and one event kind.
type DependencyOutputEvent struct {
	SessionID string
	Stdout    string
	Stderr    string
}

func (DependencyOutputEvent) isSessionEvent() {}

// CacheProgressEvent carries per-path cache restore/save progress.
type CacheProgressEvent struct {
	SessionID string
	Path      string
	Index     int
	Total     int
	Restoring bool
}

func (CacheProgressEvent) isSessionEvent() {}

// ConsoleOutputEvent carries serial console output from the VM.
type ConsoleOutputEvent struct {
	SessionID string
	Output    string
}

func (ConsoleOutputEvent) isSessionEvent() {}

// PullRequestEvent carries information about the PR a session works on.
type PullRequestEvent struct {
	SessionID string
	URL       string
	// Ref is the forge's own identifier for the PR; opaque to kvarn.
	Ref    string
	Branch string
}

func (PullRequestEvent) isSessionEvent() {}

// CostUpdateKind identifies what kind of cost transition a CostEvent reports.
type CostUpdateKind int

const (
	CostUpdateWarning    CostUpdateKind = 1
	CostUpdateOverBudget CostUpdateKind = 2
	CostUpdateFinal      CostUpdateKind = 3
)

// CostEvent carries an LLM spend snapshot, either when a budget transition
// fires mid-run (warning, over-budget) or as a final summary at run end.
type CostEvent struct {
	SessionID string
	Kind      CostUpdateKind
	Report    cost.Report
	Limit     cost.Limit
}

func (CostEvent) isSessionEvent() {}

// UserMessageEvent records a message a user sent to an interactive session.
// The first turn starts from the job prompt, so the first event of this kind
// belongs to the second turn or to a message sent into the first one.
type UserMessageEvent struct {
	SessionID string
	Text      string
	// Attachments describe the files sent with the message, without their
	// content. Manager.AttachmentData returns the bytes by digest.
	Attachments []Attachment
	// KeyID is the API key that sent the message. Empty when auth is disabled.
	KeyID string
	// IdempotencyKey is the key the sender chose for the message, or empty. A
	// client can use it to match the recorded message to the one it sent.
	IdempotencyKey string
}

func (UserMessageEvent) isSessionEvent() {}

// InputRequestedEvent records that the agent asked the user a question and
// ended its turn to wait for the answer.
type InputRequestedEvent struct {
	SessionID string
	// Turn is the turn that asked.
	Turn     int
	Question string
	// Choices are suggested answers. Empty means a free-text answer. The user
	// can always answer with other text.
	Choices []string
}

func (InputRequestedEvent) isSessionEvent() {}

// TurnPhase marks where one turn of an interactive session stands.
type TurnPhase int

const (
	// TurnStarted is a user message (or the job prompt) reaching the agent.
	TurnStarted TurnPhase = 1
	// TurnEnded is the agent stopping. The event carries the outcome.
	TurnEnded TurnPhase = 2
)

// TurnOutcome is how a turn ended.
type TurnOutcome int

const (
	// TurnOutcomeReply is a turn where the agent reported what it did and
	// stopped to wait for the user.
	TurnOutcomeReply TurnOutcome = 1
	// TurnOutcomeInputRequested is a turn where the agent asked a question. An
	// InputRequestedEvent precedes the end of the turn.
	TurnOutcomeInputRequested TurnOutcome = 2
	// TurnOutcomeInterrupted is a turn stopped before the agent finished: by
	// InterruptSession, or by an orchestrator that stopped under it.
	TurnOutcomeInterrupted TurnOutcome = 3
	// TurnOutcomeFailed is a turn the agent could not finish because of an
	// error. The session survives it.
	TurnOutcomeFailed TurnOutcome = 4
	// TurnOutcomeBudget is a turn stopped because it reached a budget: the
	// cap on one turn, or the session total. A BudgetEvent before the end of
	// the turn says which. The session survives it; after the session total,
	// the next turn waits for a raise.
	TurnOutcomeBudget TurnOutcome = 5
)

// TurnEvent brackets one turn of an interactive session: the work the agent
// does from one user message until it stops. One turn holds many model calls,
// which AgentTurnEvent brackets.
type TurnEvent struct {
	SessionID string
	Phase     TurnPhase
	// Turn is the 1-based turn number. The turn of the job prompt is 1.
	Turn int
	// Outcome is set on TurnEnded.
	Outcome TurnOutcome
	// Error says why a turn failed or was interrupted. Empty otherwise.
	Error string
}

func (TurnEvent) isSessionEvent() {}

// LifecyclePhase marks which half of a suspend/resume cycle a LifecycleEvent
// reports.
type LifecyclePhase int

const (
	// LifecycleSuspended is the VM saved and its capacity released.
	LifecycleSuspended LifecyclePhase = 1
	// LifecycleResumed is the session back on a live VM.
	LifecycleResumed LifecyclePhase = 2
)

// LifecycleMethod is how a suspend or a resume was done.
type LifecycleMethod int

const (
	// LifecycleMemorySnapshot means the VM's memory and disk were saved (on
	// suspend) or restored (on resume). The agent's shells and processes
	// survive.
	LifecycleMemorySnapshot LifecycleMethod = 1
	// LifecycleCheckpoint means only the checkpoint commit was kept (on
	// suspend), or a fresh VM was booted from it (on resume, a cold
	// rehydrate). Processes in the guest do not survive.
	LifecycleCheckpoint LifecycleMethod = 2
)

// LifecycleEvent records one completed suspend or resume of an interactive
// session. The state changes say that a suspend or a resume started; this event
// says how it was done and how long it took.
type LifecycleEvent struct {
	SessionID string
	Phase     LifecyclePhase
	Method    LifecycleMethod
	// Duration is how long the suspend or the resume took.
	Duration time.Duration
	// Reason is why the session was suspended or resumed, such as "idle" or
	// "requested".
	Reason string
	// Error says why the memory snapshot was not used, when the method is
	// LifecycleCheckpoint because the snapshot failed. Empty otherwise.
	Error string
}

func (LifecycleEvent) isSessionEvent() {}

// CheckpointEvent records the commit a finished turn left in the session's
// host clone. Nothing reaches the forge until the session is submitted, so this
// commit is the durable copy of the work so far.
type CheckpointEvent struct {
	SessionID string
	// Turn is the turn the checkpoint closes.
	Turn int
	// Commit is the SHA of the checkpoint commit.
	Commit string
	// ChangedFiles is how many files differ from the session's base commit.
	ChangedFiles int
}

func (CheckpointEvent) isSessionEvent() {}

// BudgetEventKind is what a BudgetEvent reports.
type BudgetEventKind int

const (
	// BudgetReached is the session total spent. The turn in progress stops,
	// and no new turn starts until a client raises the budget. Submitting the
	// work that exists stays possible.
	BudgetReached BudgetEventKind = 1
	// BudgetRaised is a client that set a new session total.
	BudgetRaised BudgetEventKind = 2
	// BudgetTurnCapReached is one turn that reached the cap on a single turn.
	// That turn stops; the next message starts a new turn with a fresh turn
	// budget.
	BudgetTurnCapReached BudgetEventKind = 3
)

// BudgetEvent records a change in the budget of an interactive session. The
// CostEvent of a job run reports the same spend; this event adds what only a
// chat has: a turn cap, a ceiling, and who raised the total.
type BudgetEvent struct {
	SessionID string
	Kind      BudgetEventKind
	// SpentUSD is what the session has spent in all, at the moment of the
	// event.
	SpentUSD float64
	// LimitUSD is the session total in force after the event. For
	// BudgetRaised it is the new total.
	LimitUSD float64
	// PreviousLimitUSD is the session total before a raise. Set only for
	// BudgetRaised.
	PreviousLimitUSD float64
	// CeilingUSD is the highest value the session total may be raised to.
	CeilingUSD float64
	// TurnSpentUSD and TurnLimitUSD are what the turn spent and the turn cap.
	// Set only for BudgetTurnCapReached.
	TurnSpentUSD float64
	TurnLimitUSD float64
	// Turn is the turn the event happened in, or 0 for a raise between turns.
	Turn int
	// KeyID is the API key that raised the budget. Set only for BudgetRaised,
	// and empty when auth is disabled.
	KeyID string
}

func (BudgetEvent) isSessionEvent() {}

// BudgetRaise is a client's request to set the session total of an
// interactive session, after the caller checked it with
// limits.ValidateRaise.
type BudgetRaise struct {
	// MaxUSD is the new session total.
	MaxUSD float64
	// PreviousUSD is the session total before the raise.
	PreviousUSD float64
	// SpentUSD is what the session has spent.
	SpentUSD float64
	// CeilingUSD is the session's ceiling, recorded on the event.
	CeilingUSD float64
	// Turn is the turn in progress, or 0 between turns.
	Turn int
	// KeyID is the API key that asked. Empty when auth is disabled.
	KeyID string
}

// WatchEvent pairs an Event with the durable sequence number assigned when it
// was persisted. Seq is 0 for ephemeral events (broadcast live-only, never
// replayed).
type WatchEvent struct {
	Seq int64
	// At is when the event happened: the time the store recorded it for a
	// durable event, the time it was broadcast for an ephemeral one. It travels
	// with the event so a client reading recorded history measures the same
	// durations a client watching live does.
	At    time.Time
	Event Event
}

// Manager provides operations for managing sessions. It owns the live pub/sub
// hub and delegates all persistence to a Store, layering replayable history and
// reconnect-from-cursor streaming on top.
// CreateParams describes a session to create. ProjectName, Prompt and Mode are
// always set; the PR fields are populated for a feedback run, which knows its
// pull request up front, and left empty for a fresh job.
type CreateParams struct {
	ProjectName string
	Prompt      string
	Mode        string
	// ModeSpecJSON is the inline mode definition the submission carried; see
	// the field of the same name on Session. Empty for a submission that named
	// a mode instead of defining one.
	ModeSpecJSON string
	// ValidationJSON is the validation steps the submission added; see the
	// field of the same name on Session.
	ValidationJSON  string
	PRRef           string
	HeadBranch      string
	BaseBranch      string
	ParentSessionID string
	KeyID           string
	Priority        int
	// Continuation marks a submission that named an existing pull request; see
	// the field of the same name on Session.
	Continuation bool
	// IdempotencyKey claims the submission for the caller's key; see the field
	// of the same name on Session. Empty for a submission with no key.
	IdempotencyKey string
	// Metadata is the caller's annotations on the submission; see the field of
	// the same name on Session. Nil for a submission that carried none.
	Metadata map[string]string
	// Attachments are the files the submission carried, already checked with
	// attachment.Prepare. Create computes each size and digest from the
	// content, so the stored record always describes the stored bytes.
	Attachments []attachment.File
	// Interactive marks a chat session; see the field of the same name on
	// Session.
	Interactive bool
	// PreviewRequest is what the submission asked for the chat's preview; see
	// the field of the same name on Session.
	PreviewRequest PreviewChoice
}

type Manager interface {
	// Create persists a new session. It returns ErrIdempotencyConflict when the
	// params carry an idempotency key that another session in the project
	// already holds; FindByIdempotencyKey then resolves that session.
	Create(ctx context.Context, params CreateParams) (*Session, error)
	Get(ctx context.Context, id string) (*Session, error)
	// FindByIdempotencyKey returns the session holding key within project, or
	// nil when none does.
	FindByIdempotencyKey(ctx context.Context, project, key string) (*Session, error)
	// AttachmentData returns the content of a stored attachment by its
	// digest. It returns ErrAttachmentNotFound when no session holds it.
	AttachmentData(ctx context.Context, sha256 string) ([]byte, error)
	List(ctx context.Context, filter SessionFilter) ([]*Session, error)
	UpdateState(ctx context.Context, id string, state State, message string) error
	// UpdateCost persists the latest cost snapshot on the session. Watchers
	// see it on the next state change; mid-run snapshots are also broadcast
	// via an explicit CostEvent through EmitEvent.
	UpdateCost(ctx context.Context, id string, report cost.Report) error
	// SetPullRequest persists the PR URL, ref and head branch on the session
	// and broadcasts a PullRequestEvent.
	SetPullRequest(ctx context.Context, id, url, ref, branch string) error
	// SetResult persists what the run produced in writing. It is the durable
	// copy of an answer that a mode delivering nowhere would otherwise leave
	// only in the event log.
	SetResult(ctx context.Context, id, result string) error
	// SetPullRequestWritten records the pull request text the session wrote.
	SetPullRequestWritten(ctx context.Context, id string, text PullRequestText) error
	Fail(ctx context.Context, id string, err error) error
	// EmitEvent persists the event when its kind is durable and broadcasts it to
	// watchers; ephemeral kinds are broadcast live-only with Seq 0.
	EmitEvent(ctx context.Context, id string, event Event) error
	// Watch returns a channel that replays history with seq > fromSeq, then
	// streams live events. The channel is closed when the session reaches a
	// terminal state or ctx is cancelled. StateAwaitingInput and
	// StateSuspended are not terminal, so a watcher of an interactive session
	// stays attached across its turns and across suspend and resume.
	Watch(ctx context.Context, id string, fromSeq int64) (<-chan WatchEvent, error)
	// ListEvents returns durable history with seq > afterSeq for polling.
	ListEvents(ctx context.Context, id string, afterSeq int64, limit int) ([]WatchEvent, error)

	// ListPending returns backlog entries in dispatch order.
	ListPending(ctx context.Context, q PendingQuery) ([]*Session, error)
	// CountPending returns how many sessions are waiting in the backlog.
	CountPending(ctx context.Context) (int, error)
	// TransitionPending atomically moves a session out of StatePending and
	// broadcasts the resulting state change, reporting false when the session
	// had already left the backlog.
	TransitionPending(ctx context.Context, id string, to PendingTransition) (bool, error)
	// UpdatePendingPriority reorders a backlog entry, returning the priority it
	// replaced and false when the session is no longer pending.
	UpdatePendingPriority(ctx context.Context, id string, priority int) (int, bool, error)
	// ExpirePending fails backlog entries queued before cutoff.
	ExpirePending(ctx context.Context, cutoff time.Time, reason string) ([]string, error)
	// RequeueRun returns a live run to the backlog and broadcasts the state
	// change, reporting false when the run had already advanced past the
	// states it is safe to re-run from.
	RequeueRun(ctx context.Context, id string, opts RequeueOpts) (bool, error)

	// SaveDelivery stores the delivery for a session, replacing any earlier
	// one. See Store.SaveDelivery.
	SaveDelivery(ctx context.Context, d *Delivery) error
	// ListDeliveries returns every stored delivery, oldest first.
	ListDeliveries(ctx context.Context) ([]*Delivery, error)
	// DeleteDelivery removes the delivery for a session, if there is one.
	DeleteDelivery(ctx context.Context, sessionID string) error

	// AddUserMessage records a message a user sent to an interactive session
	// and broadcasts it as a UserMessageEvent. It returns the durable sequence
	// of the event. A message whose idempotency key the session already
	// recorded is not recorded again: AddUserMessage then returns the sequence
	// of the first one and duplicate true, and broadcasts nothing.
	AddUserMessage(ctx context.Context, id string, msg UserMessage) (seq int64, duplicate bool, err error)
	// PutTranscript stores the agent transcript of a session, replacing the
	// one stored before. See Store.PutTranscript.
	PutTranscript(ctx context.Context, id string, data []byte) error
	// GetTranscript returns the stored agent transcript, or
	// ErrTranscriptNotFound.
	GetTranscript(ctx context.Context, id string) ([]byte, error)
	// SaveSuspendInfo stores where an interactive session's work is on the
	// host, replacing the record stored before. See Store.SaveSuspendInfo.
	SaveSuspendInfo(ctx context.Context, info *SuspendInfo) error
	// GetSuspendInfo returns the stored record, or ErrSuspendInfoNotFound.
	GetSuspendInfo(ctx context.Context, id string) (*SuspendInfo, error)
	// DeleteSuspendInfo removes the record, if there is one.
	DeleteSuspendInfo(ctx context.Context, id string) error
	// RaiseBudget stores raise.MaxUSD as the session's BudgetMaxUSD and
	// then records and broadcasts a BudgetEvent of kind BudgetRaised. It does
	// not check the value: limits.ValidateRaise does that first. The new
	// total is stored before the event, so a reader that sees the event also
	// sees the total.
	RaiseBudget(ctx context.Context, id string, raise BudgetRaise) error
	// DecidePreview stores the preview decision of an interactive session.
	// See Store.DecidePreview.
	DecidePreview(ctx context.Context, id string, decision PreviewChoice, label string) error

	// SaveAbandonedBranch records a branch a delivery left on the forge
	// without a pull request. See Store.SaveAbandonedBranch.
	SaveAbandonedBranch(ctx context.Context, b *AbandonedBranch) error
	// ListAbandonedBranches returns the records abandoned before cutoff,
	// oldest first.
	ListAbandonedBranches(ctx context.Context, cutoff time.Time) ([]*AbandonedBranch, error)
	// DeleteAbandonedBranch removes the record, if there is one.
	DeleteAbandonedBranch(ctx context.Context, project, branch string) error
}

// UserMessage is a message a user sends to an interactive session.
type UserMessage struct {
	Text string
	// Attachments are the files sent with the message, already checked with
	// attachment.Prepare. Their content is stored with the session, so a
	// message that waits for a suspended session to resume does not lose them.
	Attachments []attachment.File
	// KeyID is the API key that sent the message. Empty when auth is disabled.
	KeyID string
	// IdempotencyKey makes a retried send safe: the session records a message
	// with a given key once. Empty means no key, and every send is recorded.
	IdempotencyKey string
}

// SuspendInfo records where the work of an interactive session is on the host.
// Resume reads it to get the session a VM again: from the memory snapshot when
// SnapshotDir names one, and otherwise by a cold boot from HeadCommit and
// CheckpointCommit in ClonePath. The orchestrator writes it at each checkpoint
// and at each suspend, so it is always enough for a cold boot.
//
// The store keeps only the record. The directories it names are the
// orchestrator's to create and delete.
type SuspendInfo struct {
	SessionID string
	// SnapshotDir is the directory that holds the saved VM, or empty when no
	// memory snapshot exists.
	SnapshotDir string
	// ClonePath is the durable host clone that holds the checkpoint commits.
	ClonePath string
	// BaseCommit is the commit the session's changes are measured against.
	// A cold boot starts from CheckpointCommit, but the diff that goes into a
	// pull request still starts here.
	BaseCommit string
	// CheckpointCommit is the SHA of the newest checkpoint commit in
	// ClonePath, or empty when no turn has finished. Its tree is the guest's
	// workspace.
	CheckpointCommit string
	// HeadCommit is the SHA of the guest's HEAD commit as the host last saw
	// it, or empty when the guest has made no commit of its own or the record
	// is older than this field. When it differs from CheckpointCommit, the
	// workspace has changes that are not committed, and CheckpointCommit is a
	// commit on top of HeadCommit that holds them.
	HeadCommit string
	UpdatedAt        time.Time
}
