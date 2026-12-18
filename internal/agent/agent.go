package agent

import (
	"context"
	"time"

	"github.com/aholstenson/kvarn/internal/agent/cost"
	"github.com/aholstenson/kvarn/internal/agent/repocontext"
	"github.com/aholstenson/kvarn/internal/attachment"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/project"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// ProgressEvent represents an event emitted by an agent during execution.
type ProgressEvent interface {
	isProgressEvent()
}

// ProgressTextMessage carries a complete LLM reply (intermediate or final).
type ProgressTextMessage struct {
	AgentID string // empty for the parent agent; sub-agent identifier otherwise
	Text    string
	Final   bool
}

func (ProgressTextMessage) isProgressEvent() {}

// ProgressToolUse signals that the agent is invoking a tool.
type ProgressToolUse struct {
	AgentID       string
	ToolID        string
	ArgumentsJSON string
}

func (ProgressToolUse) isProgressEvent() {}

// ProgressToolResult carries the result of a tool invocation.
type ProgressToolResult struct {
	AgentID string
	ToolID  string
	Result  string
	IsError bool
}

func (ProgressToolResult) isProgressEvent() {}

// TurnPhase marks where one model call stands in its lifecycle.
type TurnPhase int

const (
	// TurnStarted is the request leaving for the provider.
	TurnStarted TurnPhase = iota + 1
	// TurnResponding is the first token coming back, so the wait on the
	// provider is over.
	TurnResponding
	// TurnEnded is the model finishing its reply. Tool calls run after it.
	TurnEnded
)

// ProgressTurn brackets one model call. It is what separates time spent
// waiting on the model from time spent running a tool: without it the progress
// stream is silent for as long as the model reasons, which looks exactly like
// a tool that has hung.
type ProgressTurn struct {
	AgentID string // empty for the parent agent; sub-agent identifier otherwise
	Phase   TurnPhase
	// Step is the 1-based model call within this agent's conversation.
	Step int
	// Model is the model being called, as configured.
	Model string
	// Final is set on TurnEnded when the model ended the run rather than
	// pausing for tools.
	Final bool
}

func (ProgressTurn) isProgressEvent() {}

// ProgressRetry reports one failed attempt at a model call and the pause
// before the next one. It always falls between the turn's start and its first
// token: a stream is never retried once it has produced output.
type ProgressRetry struct {
	AgentID string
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

func (ProgressRetry) isProgressEvent() {}

// SubAgentPhase marks where one sub-agent run stands in its lifecycle.
type SubAgentPhase int

const (
	// SubAgentStarted is the sub-agent run starting its own loop.
	SubAgentStarted SubAgentPhase = iota + 1
	// SubAgentFinished is the sub-agent run returning to the parent, with an
	// answer or with an error.
	SubAgentFinished
)

// ProgressSubAgent brackets one sub-agent run. The parent's tool call stays
// open for as long as the sub-agent works, so without these two events a
// watcher cannot tell which of several parallel runs the parent still waits
// on.
type ProgressSubAgent struct {
	// AgentID is the identifier every event of this run carries, such as
	// "explore#1".
	AgentID string
	// Name is the sub-agent type, such as "explore".
	Name string
	// Description is why the parent started the run, in the parent's words.
	Description string
	Phase       SubAgentPhase
	// Model is the model the run calls, as configured.
	Model string
	// Steps is how many model calls the run made. Set on SubAgentFinished.
	Steps int
	// Duration is how long the run took. Set on SubAgentFinished.
	Duration time.Duration
	// Error is why the run failed. Empty when it returned an answer.
	Error string
}

func (ProgressSubAgent) isProgressEvent() {}

// ProgressCostUpdate carries a cost update for the running job. Kind reports
// what the update represents: a soft warning (the WarnFraction was just
// crossed), an over-budget signal (the hard limit was hit), or a final
// snapshot at end of run.
type ProgressCostUpdate struct {
	Kind   CostUpdateKind
	Report cost.Report
	Limit  cost.Limit
}

func (ProgressCostUpdate) isProgressEvent() {}

// CostUpdateKind tags the meaning of a ProgressCostUpdate.
type CostUpdateKind int

const (
	CostUpdateWarning CostUpdateKind = iota + 1
	CostUpdateOverBudget
	CostUpdateFinal
)

// Mode identifies the high-level steering mode of an agent run (e.g. implement,
// review). Concrete Mode values are owned by individual agent implementations;
// this package only carries them on Context so callers can select one.
type Mode interface {
	ModeName() string
	// WritesChanges reports whether the mode is expected to modify files.
	// Read-only modes (review, research) return false; the orchestrator and
	// `run` CLI use this to skip validation and PR submission.
	WritesChanges() bool
}

// Context holds all the information an agent needs to perform work inside a VM.
type Context struct {
	ProjectName string
	RepoURL     string
	Branch      string
	WorkingDir  string // path inside VM
	SessionID   string // persistent shell session ID
	Prompt      string
	Mode        Mode // optional; agent supplies its own default when nil
	Runner      sandbox.RunnerProxy
	RepoContext *repocontext.RepoContext
	// PullRequest is the resolved pull-request content configuration for this
	// run: the conventions the summary should follow and the sections its body
	// should carry. The zero value asks for the built-in shape.
	PullRequest forgeconfig.Content
	OnProgress  func(event ProgressEvent)
	// Cost is the per-job spend tracker. When non-nil the agent should record
	// LLM token usage through it and consult it for budget enforcement.
	Cost *cost.Tracker
	// MergeTarget is the branch this run may merge and Checkpointer is how a
	// finished merge becomes a commit. Both are set or neither is: the tools
	// that merge are only offered when there is something to merge and somewhere
	// for the result to go.
	MergeTarget  *MergeTarget
	Checkpointer Checkpointer
	// PromptAttachments are the files that go into the first message, as
	// PromptAttachmentPlanner chose them. The task message in Prompt already
	// lists them.
	PromptAttachments []attachment.File
	// Preview is the preview an interactive session serves from its VM, or
	// nil when it serves none. Only the parent of an interactive
	// conversation uses it.
	Preview *ChatPreview
	// ChatGit is set when the agent commits its own work with git in the
	// guest. It is nil for every run that does not commit, which includes
	// every batch mode: there the host makes the commits from a flat diff.
	ChatGit *ChatGit
}

// ChatGit tells an agent that commits its own work where its branches are.
// The guest's origin remote is a read-only endpoint on the host, so
// `git fetch origin` gets the newest branches and a push never works.
type ChatGit struct {
	// BaseBranch is the branch to merge from. The guest sees it as
	// origin/<BaseBranch>.
	BaseBranch string
	// HeadBranch is the head branch of the pull request. It is empty until a
	// submit opens a pull request.
	HeadBranch string
	// RecentCommits are the subjects of recent commits, newest first. They
	// show the agent the commit message style of the repository.
	RecentCommits []string
}

// PromptAttachmentPlanner is implemented by an agent that can put files into
// the first message to its model. Only the agent knows which model a run
// uses, so only the agent can tell whether the model accepts a file.
type PromptAttachmentPlanner interface {
	// PlanPromptAttachments returns the files from candidates that go into
	// the first message. A file whose delivery asks for the prompt is always
	// in the result, or the call fails naming it, because the submitter asked
	// for it. A file with automatic delivery is in the result only when the
	// model accepts it. It makes no call to the model.
	PlanPromptAttachments(ctx context.Context, candidates []attachment.File) ([]attachment.File, error)
}

// InteractivePromptAttachmentPlanner is implemented by an agent whose
// interactive sessions can run on another model than its jobs. It answers the
// same question as PromptAttachmentPlanner for the model of an interactive
// session, so a check made when a chat message or a chat job is submitted
// agrees with the turn that reads the files.
type InteractivePromptAttachmentPlanner interface {
	PlanInteractivePromptAttachments(ctx context.Context, candidates []attachment.File) ([]attachment.File, error)
}

// MergeTarget is the branch a run may merge, and the exact commit of it that was
// shipped into the guest.
//
// The commit is carried alongside the name because the two answer different
// questions: the guest merges what it was given, and the commit the host records
// as the second parent has to be that same commit — not wherever the branch has
// moved to since.
type MergeTarget struct {
	Branch string
	SHA    string
}

// Checkpointer records a commit boundary mid-run: the host extracts what the
// guest has and turns it into a commit that will be pushed with the rest of the
// run's work.
//
// It exists because a run is no longer one flat diff. A merge has to become its
// own commit, with its own parents, at the moment it is resolved — extraction
// reads the live worktree, so there is no replaying it later.
type Checkpointer interface {
	Checkpoint(ctx context.Context, req CheckpointRequest) error
}

// CheckpointKind says what sort of commit boundary is being recorded.
type CheckpointKind int

const (
	// CheckpointMerge records a merge: a commit with the run's head and the
	// merged commit as its two parents.
	CheckpointMerge CheckpointKind = iota + 1
	// CheckpointTurn records the end of a turn of an interactive
	// conversation: a single-parent commit of the workspace as it stands. The
	// host records it on its own, so it has no MergeParent and no GuestCommit.
	CheckpointTurn
)

// CheckpointRequest describes one commit boundary.
type CheckpointRequest struct {
	Kind    CheckpointKind
	Message string
	// MergeParent is the second parent of the commit to record. Empty would be
	// an ordinary single-parent commit, which is the seam a general commit tool
	// would reuse; nothing asks for that today.
	MergeParent string
	// GuestCommit is what the guest recorded for this boundary. It becomes the
	// revision later change detection measures against.
	GuestCommit string
}

// Result holds the outcome of an agent run, including a summary suitable for
// commit messages and PR descriptions.
type Result struct {
	Title       string // short summary for commit message / PR title
	Description string // detailed description for PR body
	// Cost is the final spend snapshot for the run. Populated on both success
	// and failure paths so partial spend can still be reported.
	Cost cost.Report
}

// Agent defines the interface for agentic execution inside a VM. Start opens a
// stateful conversation against the LLM so the orchestrator can drive multiple
// turns (first run plus optional retries after validation failure) without the
// agent implementation losing its message history.
type Agent interface {
	// Start opens a stateful conversation. The first Run consumes the prompt
	// from agentCtx.Prompt; subsequent Runs append the followup string as the
	// next user message.
	Start(ctx context.Context, agentCtx *Context) (Conversation, error)
}

// Conversation is a multi-call handle returned by Agent.Start. The same handle
// can be driven through several Run turns so the LLM keeps the full message
// history (including tool calls and their results) across iterations.
type Conversation interface {
	// Run executes one agentic turn against the persistent message history.
	// An empty followup is only valid on the first call (the constructor's
	// prompt is used). Returns the assistant's final text for this turn.
	Run(ctx context.Context, followup string) (string, error)

	// Summarize produces the commit title + PR body after a successful final
	// turn. Splitting this out from Run means the cheap summary call is
	// skipped on intermediate iterations.
	Summarize(ctx context.Context) (*Result, error)

	// Close releases any resources held by the conversation. Safe to call
	// after Summarize. Callers should use `defer conv.Close()`.
	Close() error
}

// PromptCheck is one prompt validation step to check a run's work against.
type PromptCheck struct {
	Step project.Step
	// BaseCommit is the commit the run started from, so the change under
	// check is everything in the workspace since it.
	BaseCommit string
}

// PromptValidator is implemented by a Conversation that can check prompt
// validation steps. The check runs in its own agent, with none of the
// conversation's history: an agent does not judge its own work. It shares
// the conversation's models, cost tracker and progress reporting, so the
// check is configured, paid for and watched like the rest of the run.
type PromptValidator interface {
	ValidatePrompt(ctx context.Context, check PromptCheck) (sandbox.PromptVerdict, error)
}

// PullRequestRevision is what a revision of a pull request's title and
// description starts from.
type PullRequestRevision struct {
	// Title and Description are the pull request's text as it stands now.
	// Description has no operator footer, which is applied again afterwards.
	Title       string
	Description string
	// Diff is the whole pull request's diff, including the commit the run just
	// pushed. It can be truncated, or empty when the forge could not supply it.
	Diff string
}

// PullRequestReviser is implemented by a Conversation that can revise the
// title and description of the pull request its run committed onto, so they
// describe the pull request as a whole after the run's commit. The revision
// runs in the conversation itself, because the run's own history is the best
// record of what changed and why.
type PullRequestReviser interface {
	RevisePullRequest(ctx context.Context, in PullRequestRevision) (*Result, error)
}

// PromptJudge returns the judge for prompt validation steps in a run driven
// by conv, or nil when conv cannot check them. A nil judge makes validation
// skip prompt steps rather than pass them.
func PromptJudge(conv Conversation, baseCommit string) sandbox.PromptJudge {
	v, ok := conv.(PromptValidator)
	if !ok {
		return nil
	}
	return func(ctx context.Context, step project.Step) (sandbox.PromptVerdict, error) {
		return v.ValidatePrompt(ctx, PromptCheck{Step: step, BaseCommit: baseCommit})
	}
}

// RunOnce is the convenience wrapper that preserves the old "single
// conversation, summary baked in" semantics for callers that don't need
// retries. It performs Start → Run("") → (Summarize for writing modes) → Close.
func RunOnce(ctx context.Context, a Agent, agentCtx *Context) (*Result, error) {
	conv, err := a.Start(ctx, agentCtx)
	if err != nil {
		return nil, err
	}
	defer conv.Close()

	finalText, err := conv.Run(ctx, "")
	if err != nil {
		return nil, err
	}

	writes := agentCtx.Mode == nil || agentCtx.Mode.WritesChanges()
	if !writes {
		return &Result{Description: finalText}, nil
	}

	return conv.Summarize(ctx)
}
