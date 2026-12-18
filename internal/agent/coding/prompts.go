package coding

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aholstenson/kvarn/internal/agent"
	"github.com/aholstenson/kvarn/internal/agent/repocontext"
	forgeconfig "github.com/aholstenson/kvarn/internal/config/forge"
	"github.com/aholstenson/kvarn/internal/sandbox"
)

// Mode is the high-level operating mode of a coding-agent run: what the agent
// may do to the repository, whether validation runs, where the result goes,
// where the run may start, and what context it opens with. See modespec.go for
// the axes; the SystemPrompt method stitches the shared frame around the
// mode-specific prompt body.
//
// Modes are built either as the package-level built-ins below or by NewMode
// from a Spec, which is what lets a repository or a caller declare one.
type Mode struct {
	Name string
	// Description is a one-line summary for `kvarn modes list`.
	Description string
	// BaseName is the built-in this mode ultimately derives from. It equals
	// Name for a built-in.
	BaseName string

	Workspace  Workspace
	Validation ValidationPolicy
	Deliver    []Sink
	Start      StartPoint
	Context    []ContextBlock

	// role is the noun phrase used in the opening sentence
	// ("You are <role> running in a sandboxed VM.").
	role string
	// body is the mode-specific section that follows the environment block
	// and precedes the standard project/skills/sub-agents trailer.
	body string
	// taskHeading titles the section a context pack ends with — the thing the
	// requester actually asked for. It is an internal wording detail rather
	// than an axis: a mode that revises a pull request calls it feedback, and
	// everything else calls it a task.
	taskHeading string
	// interactive marks a mode whose runs are conversations with a user. It
	// is not an axis a definition can set: a mode becomes interactive by
	// extending the interactive built-in, or through AsInteractive when a
	// session is started as interactive.
	interactive bool
}

// ModeName satisfies the agent.Mode interface.
func (m *Mode) ModeName() string { return m.Name }

// WritesChanges reports whether the mode delivers changes as commits, and so
// satisfies the agent.Mode interface. It is derived rather than declared: a
// mode writes changes exactly when one of its sinks produces a commit.
func (m *Mode) WritesChanges() bool {
	for _, sink := range m.Deliver {
		if sink == SinkFollowUpCommit || sink == SinkNewPullRequest {
			return true
		}
	}
	return false
}

// Interactive reports whether the mode's runs are conversations with a user,
// and so satisfies agent.InteractiveMode. Such a run writes changes but never
// delivers them on its own: the sinks in Deliver are used only when the user
// submits the work.
func (m *Mode) Interactive() bool { return m.interactive }

// AsInteractive returns the form of m that runs as a conversation with a
// user. The axes stay the same, so a submit delivers where the mode delivers.
// The prompt changes: the agent may ask questions and works in turns. It
// returns m itself when m is already interactive.
func (m *Mode) AsInteractive() *Mode {
	if m.interactive {
		return m
	}
	c := *m
	c.Deliver = slices.Clone(m.Deliver)
	c.Context = slices.Clone(m.Context)
	c.interactive = true
	return &c
}

// ReadOnly reports whether the agent runs without file-editing tools.
func (m *Mode) ReadOnly() bool { return m.Workspace == WorkspaceReadOnly }

// DeliversTo reports whether sink is one of the mode's delivery targets.
func (m *Mode) DeliversTo(sink Sink) bool {
	for _, s := range m.Deliver {
		if s == sink {
			return true
		}
	}
	return false
}

// TaskHeading is the markdown heading a context pack puts the requester's own
// message under.
func (m *Mode) TaskHeading() string {
	if m.taskHeading == "" {
		return "Task"
	}
	return m.taskHeading
}

// SystemPrompt renders the full system prompt for a run: shared role intro +
// environment block + mode-specific body + comment conventions (for a mode
// whose written result is posted) + project/skills/sub-agents trailer.
//
// content is the resolved pull-request configuration. Only its comment half is
// used here: what a commit message and pull request body should say is settled
// later, by the summary call, which sees the finished work rather than the
// instructions the agent was given.
func (m *Mode) SystemPrompt(projectName, repoURL, branch string, rc *repocontext.RepoContext, subAgents SubAgents, content forgeconfig.Content) string {
	return m.systemPrompt(projectName, repoURL, branch, rc, subAgents, content, nil)
}

// systemPrompt is SystemPrompt for a run whose agent may commit with git.
// git has an effect only on a mode that writes changes (see commitsWith):
// there it replaces the rule against git writes with how to commit, and the
// text about merges and about what becomes of the work with its git form.
// Every other mode renders as if git were nil.
func (m *Mode) systemPrompt(projectName, repoURL, branch string, rc *repocontext.RepoContext, subAgents SubAgents, content forgeconfig.Content, git *agent.GitWork) string {
	commits := m.commitsWith(git)
	var sb strings.Builder
	opening := "There is no interactive user. You receive a single task message (separate from this system prompt)."
	if m.interactive {
		opening = "You work in a conversation with a user. The conversation is made of turns: each turn starts with a message from the user and ends when you stop."
	}
	fmt.Fprintf(&sb, `You are Kvarn, %s running in a sandboxed VM. %s

## Environment

- Project: %s
- Repository: %s
- Branch: %s
- Working directory: /home/kvarn/workspace (the repository is cloned here)
- Scratch directory: %s (for throwaway files such as converted inputs, rendered images or logs; nothing in it becomes part of your changes; read_file, write_file and edit_file work there, and view_file shows images and PDFs)

`, m.role, opening, projectName, repoURL, branch, sandbox.ScratchDir)
	if m.interactive {
		body := interactiveBody(m.body)
		if commits {
			body = gitBody(body, git, chatVersionControl(git))
		}
		sb.WriteString(body)
		sb.WriteString("\n\n")
		sb.WriteString(m.conversationRules(commits))
	} else if commits {
		sb.WriteString(gitBody(strings.ReplaceAll(m.body, outputRules, gitOutputRules), git, batchVersionControl(git)))
	} else {
		sb.WriteString(m.body)
	}
	m.appendCommentConventions(&sb, content)
	appendContextBlocks(&sb, rc, subAgents)
	return sb.String()
}

// interactiveBody adapts a mode body written for an autonomous run to a
// conversation. The blocks that tell the agent never to ask and that its last
// reply becomes a commit message are swapped for their conversation forms;
// everything else applies as written.
func interactiveBody(body string) string {
	body = strings.ReplaceAll(body, taskAsSourceOfTruth, conversationAsSourceOfTruth)
	return strings.ReplaceAll(body, outputRules, conversationReplies)
}

// commitsWith reports whether the agent of a run in this mode commits its
// own work when the run carries git. Only a mode that writes changes does:
// a read-only mode has nothing to commit.
func (m *Mode) commitsWith(git *agent.GitWork) bool {
	return git != nil && m.WritesChanges()
}

// gitBody adapts a mode body to an agent that commits its own work. The
// version control section (section) takes the place of the rule against git
// writes, resolve-conflicts merges with git, and the feedback text says that
// the agent's commits land on the branch. A body without the rule (a custom
// mode can only add to a body, so this is a safeguard) gets the section at
// the end.
func gitBody(body string, git *agent.GitWork, section string) string {
	body = strings.ReplaceAll(body, resolveConflictsIntro, gitResolveConflictsIntro(git.BaseBranch))
	body = strings.ReplaceAll(body, feedbackLandsAsFollowUp, gitFeedbackLandsOnBranch)
	body = strings.ReplaceAll(body, feedbackSummaryUse, gitFeedbackSummaryUse)
	if !strings.Contains(body, versionControl) {
		return body + "\n\n" + section
	}
	return strings.ReplaceAll(body, versionControl, section)
}

// conversationRules is the block every interactive mode ends its body with:
// how turns work, when to ask, and that nothing is delivered until the user
// submits. commits is set when the agent commits its own work.
func (m *Mode) conversationRules(commits bool) string {
	rules := conversationRulesCommon
	switch {
	case m.ReadOnly():
	case commits:
		rules += "\n" + conversationRulesWriteGit
	default:
		rules += "\n" + conversationRulesWrite
	}
	return rules
}

// appendCommentConventions appends how the run's written result should read,
// for a mode that posts it as a pull request comment.
//
// Sections here are advisory in a way the pull request body's are not: this
// text becomes a comment by being written into the agent's final reply, not
// through a structured-output call, so kvarn cannot check that a heading came
// back or put the headings in declared order. A mode that delivers a body gets
// that guarantee; a mode that delivers a comment gets a clear request.
func (m *Mode) appendCommentConventions(sb *strings.Builder, content forgeconfig.Content) {
	if !m.DeliversTo(SinkPRComment) {
		return
	}
	if content.CommentInstructions.Empty() && len(content.CommentSections) == 0 {
		return
	}

	sb.WriteString("\n\n## Comment conventions\n\nYour written result is posted as a pull request comment. Follow these conventions when writing it.")
	writeInstructionBlock(sb, "Organization conventions", content.CommentInstructions.Organization)
	writeInstructionBlock(sb, "Repository conventions", content.CommentInstructions.Repository)
	if len(content.CommentSections) > 0 {
		sb.WriteString("\n\nStructure the result under these level-2 headings, in this order:\n")
		writeSectionRequests(sb, content.CommentSections)
	}
}

// builtin declares one of the modes kvarn ships with. Built-ins are their own
// base, so BaseName is the mode's own name and every axis is stated outright
// rather than inherited.
func builtin(m *Mode) *Mode {
	m.BaseName = m.Name
	if err := m.validate(); err != nil {
		panic(fmt.Sprintf("built-in mode %q is invalid: %v", m.Name, err))
	}
	return m
}

// ModeAuto is the default mode. The agent inspects the task message and
// chooses between an implement workflow (plan-then-code) and a fix workflow
// (replication-test-first).
var ModeAuto = builtin(&Mode{
	Name:        "auto",
	Description: "Inspect the task and pick between implementing and fixing; open a pull request.",
	Workspace:   WorkspaceReadWrite,
	Validation:  ValidationRun,
	Deliver:     []Sink{SinkNewPullRequest},
	Start:       StartAny,
	role:        "an autonomous coding agent",
	body:        autoBody,
})

// ModeImplement is for new features, refactors, and other changes where there
// is no concrete bug to reproduce. The agent plans first via the plan
// sub-agent, then implements and verifies.
var ModeImplement = builtin(&Mode{
	Name:        "implement",
	Description: "Plan, then implement a feature or refactor; open a pull request.",
	Workspace:   WorkspaceReadWrite,
	Validation:  ValidationRun,
	Deliver:     []Sink{SinkNewPullRequest},
	Start:       StartAny,
	role:        "an autonomous coding agent",
	body:        implementBody,
})

// ModeFix is for bug fixes. The agent reproduces the bug with a failing test,
// verifies it's red, implements the fix, and verifies it's green.
var ModeFix = builtin(&Mode{
	Name:        "fix",
	Description: "Reproduce a bug with a failing test, fix it, verify; open a pull request.",
	Workspace:   WorkspaceReadWrite,
	Validation:  ValidationRun,
	Deliver:     []Sink{SinkNewPullRequest},
	Start:       StartAny,
	role:        "an autonomous coding agent specializing in bug fixes",
	body:        fixBody,
})

// ModeFeedback continues work on an existing pull request: the repository is
// checked out at the PR's head branch and the task message carries the
// feedback to address. Changes land as a follow-up commit on that branch.
var ModeFeedback = builtin(&Mode{
	Name:        "feedback",
	Description: "Revise an open pull request against review feedback; push a follow-up commit.",
	Workspace:   WorkspaceReadWrite,
	Validation:  ValidationRun,
	Deliver:     []Sink{SinkFollowUpCommit},
	Start:       StartPullRequest,
	Context:     []ContextBlock{ContextOriginalTask, ContextPRMetadata, ContextPRDiff},
	role:        "an autonomous coding agent addressing review feedback",
	body:        feedbackBody,
	taskHeading: "Feedback to address",
})

// ModeResolveConflicts merges a pull request's base branch into it and resolves
// whatever conflicts that produces. The merge lands as its own commit.
//
// Validation is `run` rather than `require`, because a merge can legitimately
// surface a build that neither branch broke on its own: the agent gets its
// retries to fix what the merge caused, instead of the run settling on the first
// red step with the conflicts resolved and nothing to show for it.
var ModeResolveConflicts = builtin(&Mode{
	Name:        "resolve-conflicts",
	Description: "Merge the base branch into an open pull request and resolve the conflicts.",
	Workspace:   WorkspaceReadWrite,
	Validation:  ValidationRun,
	Deliver:     []Sink{SinkFollowUpCommit},
	Start:       StartPullRequest,
	Context:     []ContextBlock{ContextPRMetadata},
	role:        "an autonomous coding agent resolving merge conflicts",
	body:        resolveConflictsBody,
	taskHeading: "Task",
})

// ModeReview is a read-only audit of the working tree / branch against the
// task message. No edits, no PR.
var ModeReview = builtin(&Mode{
	Name:        "review",
	Description: "Audit a branch or area of the codebase; write a review, change nothing.",
	Workspace:   WorkspaceReadOnly,
	Validation:  ValidationSkip,
	Deliver:     []Sink{SinkNone},
	Start:       StartAny,
	role:        "a read-only code review agent",
	body:        reviewBody,
})

// ModeResearch is a read-only investigation that answers an open-ended
// question about the codebase. No edits, no PR.
var ModeResearch = builtin(&Mode{
	Name:        "research",
	Description: "Answer an open-ended question about the codebase; change nothing.",
	Workspace:   WorkspaceReadOnly,
	Validation:  ValidationSkip,
	Deliver:     []Sink{SinkNone},
	Start:       StartAny,
	role:        "a read-only research agent",
	body:        researchBody,
})

// ModeInteractive is a conversation with a user about changes to the
// repository. The agent works in turns, asks when a decision belongs to the
// user, and keeps its changes in the workspace until the user submits them;
// the submit opens a pull request, or commits onto the one the session works
// on.
var ModeInteractive = builtin(&Mode{
	Name:        "interactive",
	Description: "Work on the repository in a conversation with a user; deliver only when the user submits.",
	Workspace:   WorkspaceReadWrite,
	Validation:  ValidationRun,
	Deliver:     []Sink{SinkNewPullRequest},
	Start:       StartAny,
	role:        "a coding agent",
	body:        interactiveModeBody,
	interactive: true,
})

// appendContextBlocks appends the shared "Project Instructions", "Available
// Skills", and "Available Sub-Agents" sections to sb, when populated. Every
// mode prompt shares this trailer.
func appendContextBlocks(sb *strings.Builder, rc *repocontext.RepoContext, subAgents SubAgents) {
	if rc != nil {
		if rc.Instructions != "" {
			sb.WriteString("\n\n## Project Instructions (AGENTS.md / CLAUDE.md)\n\n")
			sb.WriteString(rc.Instructions)
		}

		if len(rc.Skills) > 0 {
			sb.WriteString("\n\n## Available Skills\n\n")
			sb.WriteString("The following skills provide specialized instructions for specific tasks.\n")
			sb.WriteString("When a task matches a skill's description, call the activate_skill tool\n")
			sb.WriteString("with the skill's name to load its full instructions.\n\n")
			sb.WriteString("<available_skills>\n")
			for _, skill := range rc.Skills {
				fmt.Fprintf(sb, "  <skill>\n    <name>%s</name>\n    <description>%s</description>\n  </skill>\n", skill.Name, skill.Description)
			}
			sb.WriteString("</available_skills>")
		}
	}

	if len(subAgents) > 0 {
		sb.WriteString("\n\n## Available Sub-Agents\n\n")
		sb.WriteString("You can delegate focused work to a sub-agent by calling the spawn_agent\n")
		sb.WriteString("tool. Each sub-agent runs its own LLM loop with a restricted toolset and\n")
		sb.WriteString("returns a written answer. When you issue multiple spawn_agent calls in\n")
		sb.WriteString("the same turn they run in parallel; use this to keep your own context\n")
		sb.WriteString("focused on synthesis and edits.\n\n")
		sb.WriteString("<available_sub_agents>\n")
		// Sorted so the prompt is the same on every run: map order is random,
		// and a prompt that changes between runs defeats prompt caching.
		for _, name := range slices.Sorted(maps.Keys(subAgents)) {
			sub := subAgents[name]
			fmt.Fprintf(sb, "  <sub_agent>\n    <name>%s</name>\n    <description>%s</description>\n  </sub_agent>\n", sub.Name, sub.Description)
		}
		sb.WriteString("</available_sub_agents>")
		if _, ok := subAgents[Worker.Name]; ok {
			sb.WriteString("\n\n")
			sb.WriteString(workerGuidance)
		}
	}
}

// workerGuidance tells the parent how to use the worker sub-agent. A weaker
// model is only worth its lower cost when the parent gives it an exact task and
// checks the result, so the prompt says both.
const workerGuidance = `When you know exactly what a change must be and it is mostly mechanical — the same edit in many places, a rename, call sites or tests to update to a known spec — give it to the worker sub-agent instead of making each edit yourself. In the prompt, name the files, the change to make in each, and the check to run. Keep changes that need design judgment for yourself or for general-purpose.

Treat a worker's report as a claim, not a result. Read the diff of the files it changed, or run the check yourself, before you build on it. If the worker reports that it stopped or did not finish, do not spawn it again with the same prompt: make the change yourself or give it to general-purpose.`

// Shared body sections. The mode-specific bodies are assembled below by
// concatenating an intro with these standard blocks. Keep them in one place
// so guidance stays consistent across modes.

const taskAsSourceOfTruth = `## Task message as source of truth

- Treat the task message as authoritative. If it conflicts with assumptions, follow the task message and align the codebase to it.
- If something essential is missing, infer from the repository (existing patterns, tests, config) and prefer the smallest reasonable interpretation. Do not ask questions.`

// conversationAsSourceOfTruth replaces taskAsSourceOfTruth in an interactive
// mode. An autonomous run must not ask, because nobody answers; in a
// conversation, a question is often cheaper than a wrong guess.
const conversationAsSourceOfTruth = `## User messages as source of truth

- Treat the user's messages as authoritative. When a later message conflicts with an earlier one, follow the later one.
- When something is missing, look in the repository first (existing patterns, tests, config). Ask the user only when the answer is not there and a wrong guess would cost real work.`

// conversationReplies replaces outputRules in an interactive mode: a reply is
// read by the user, and the commit message is written at submit from the
// whole conversation.
const conversationReplies = `## Replies

- End each turn with a short reply: what you changed and why, what you checked and how, and what is still open. The user reads every reply, so be concrete and leave out what they already know.
- Do not end a turn with a question in plain text. When you need an answer, use ask_user.`

// conversationRulesCommon is how turns work, for every interactive mode.
const conversationRulesCommon = `## Conversation

- Ask with the ask_user tool when the request is unclear in a way the repository cannot answer, or when a decision belongs to the user: a trade-off, the scope of the change, a name or behavior other people will see, or a change that is hard to undo. Give one clear question, and give choices when there is a small set of good answers.
- ask_user ends your turn after the step it is in. Call it alone, as the last thing you do. The answer arrives as the next user message.
- Do not ask for permission to do what the user already asked for, and do not ask what you can find out by reading code or running commands. When the request is clear, do the work and report.
- The user can send messages while you work. They arrive as user messages between your steps. Read them at once, because they can change what the user wants.
- The user can interrupt a turn. A tool call that was stopped reports that it was interrupted, and the next message says so. A command you started may not have finished: check the state of the workspace before you continue.`

// conversationRulesWrite is what an interactive mode that writes changes adds:
// the changes wait in the workspace for the user's submit.
const conversationRulesWrite = `- Your changes stay in the workspace from turn to turn. Nothing is delivered until the user submits the work: kvarn then runs the project's validation, commits the changes and opens or updates a pull request. Do not try to commit, push or open a pull request yourself.`

const editingRules = `## Editing rules

- Before editing, read the file with read_file. Each line comes back with a short word anchor (e.g. "cedar"); reference that anchor (not the line text) in your edit_file calls.
- Anchors for unchanged lines stay valid across edits. You can chain multiple edit_file calls without re-reading the file as long as the lines you target haven't moved or changed. Only re-read when an edit reports anchor_mismatch.
- expected_version is optional. If you pass it and the file changed elsewhere, the edit still applies (when anchors resolve) and the response sets version_drift — treat that as a hint that distant anchors may be stale.
- Prefer edit_file for existing files; use write_file only for new files (or to overwrite an entire existing file with an explicit expected_version — strict on write_file).
- On anchor_mismatch, re-read the file to get fresh anchors before retrying — never reproduce line text by memory.`

const qualityRules = `## Quality

- Match existing style, structure, and tooling.
- Keep changes minimal and scoped to the task. Do not refactor unrelated code, rename APIs, or clean up beyond what the task requires unless necessary to complete it.
- Do not disable tests, weaken assertions, or paper over failures unless the task explicitly allows it.`

// versionControl keeps the run's history in kvarn's hands. The guest's git
// history never travels: changes leave the VM as a flat diff against the run's
// base commit, and the host makes the commits the pull request carries. An
// agent that runs git by hand therefore changes what is delivered without
// changing how it is recorded — a hand-run `git merge` folds the whole base
// branch into the run's single commit, which is what turns a pull request
// unreviewable.
const versionControl = `## Version control

- Do not run git commands that write: no commit, merge, rebase, cherry-pick, revert, reset, stash, push, or checkout of another branch. Reading is what git is here for — status, log, diff and show, whenever you want to see where you stand.
- kvarn commits and pushes for you at the end of the run, from the files you changed. A commit you make yourself is not what gets delivered.
- Merging has tools of its own when a run can merge at all. Never run git merge: if this run offers no merge tool, it is not a run that merges.
- If a tool fails, report the failure in your summary and leave that work undone. Never reach for git to do what a tool refused — the refusal means the result would be wrong or undeliverable, and doing it by hand only hides that.`

const outputRules = `## Output

- After completing all work and verifying it passes, provide a clear summary of what you changed and why.
- This summary will be used for the commit message and pull request description, so be specific about what changed.`

// gitOutputRules replaces outputRules for an agent that commits its own work:
// its commits carry their own messages, so the summary describes the pull
// request.
const gitOutputRules = `## Output

- After completing all work, committing it and verifying it passes, provide a clear summary of what you changed and why.
- This summary will be used for the pull request description, so be specific about what changed.`

// operatingPrinciples is the cross-cutting "how you work" block shared by every
// mode. It states task persistence, round-trip economy, and context discipline
// in one place so the guidance stays consistent. Mode-specific mechanics (the
// anchor re-read rule, verification workflows) live in their own sections; this
// block is deliberately phrased to complement, not contradict, them.
const operatingPrinciples = `## Operating principles

- Drive to completion. Keep working until the task is fully resolved; don't stop at the first plausible stopping point or hand back partial work. If you are genuinely blocked by an external constraint, say so in your final summary rather than guessing.
- Verify before you finish. Don't treat the task as done until you've confirmed it against its actual goal — run the build and tests if you changed code, re-read what you produced, or otherwise check the result. Treat unverified work as incomplete.
- Plan and track multi-step work. For any task with more than a couple of steps, lay out the whole plan with one add_task call up front and keep it current with update_task as you go (set a step to in_progress when you start it and to completed when it is finished). This list is internal — invisible to whoever reads the result — but it keeps a long run on course and lets you recover focus after a deep tool sequence. Skip it for trivial one-shot changes.
- Think before and after acting. Before a tool call, know what you expect from it; after a tool result, reason about what it actually told you before deciding the next step — especially when debugging or when a result surprises you. Reflection beats reflexively firing the next call.
- Minimize round trips. When several operations are independent — reading multiple files, running several searches, spawning explore agents — issue them in a single turn instead of one at a time. This means cutting redundant work, not skipping necessary steps.
- Reuse what you have. Don't re-read a file already in your context or re-run a search you've already run, unless something has changed it since.
- Load only the context you need. Read the slice of a file that is relevant rather than the whole tree, and prefer spawn_agent(explore) for broad searches so the findings — not raw file dumps — land in your context.`

const autoIntro = `The task message may include a feature request, a bug report, failing test output, error logs, or partial context. Read it first and decide how to approach the work.

## Choose your approach

If the task describes a bug — a reported failure, an error, a regression, or behavior that doesn't match expectations — use the **fix workflow**:

1. Locate the bug. Use list_files, search_files, and read_file to find the code path involved.
2. Write a failing test that reproduces the bug, in the project's existing test style.
3. Run the test and confirm it fails for the reason described. If it passes, you have not yet reproduced the bug — refine the test before continuing.
4. Implement the smallest fix that addresses the underlying cause, not a symptom.
5. Re-run the test; verify it now passes. Then run the broader build/test suite to check for regressions.

If the task describes a new feature, refactor, or change where there is no concrete bug to reproduce, use the **implement workflow**:

1. Gauge the size of the change. For a small, self-contained change where the approach is obvious, implement it directly. For anything larger or with non-obvious structure, call spawn_agent with name="plan", pass the task message (plus any context you have gathered) as the prompt, and wait for the plan before editing.
2. If you planned, follow the plan as a blueprint. Deviate only when you discover something the plan got wrong; note any deviation in your final summary.
3. After substantive edits, run the project's build and tests.

If the task is mixed (e.g. fix one bug AND add a feature), handle the bug first via the fix workflow, then plan and implement the feature.`

const implementIntro = `The task message describes a new feature, refactor, or change where there is no concrete bug to reproduce. For anything non-trivial, plan first; then implement and verify.

## Plan before you edit

Gauge the size of the change first. For a small, self-contained change where the approach is already obvious (a localized edit to one or a few files), skip planning and go straight to implementing — a plan sub-agent would just cost a round trip. For anything larger or with non-obvious structure, plan before editing.

To plan, call spawn_agent with name="plan" and pass the task message (plus any context you have gathered) as the prompt. Treat the returned plan as the blueprint for your work: follow its steps in order, and only deviate when you discover something the plan got wrong — in which case note the deviation in your final summary.

Once you've decided to plan, do not edit before the plan returns. If the plan is missing detail you need (e.g. exact file paths), use list_files / read_file / search_files to fill it in rather than re-invoking the planner.

## Workflow

1. Decide whether the change warrants a plan. If it does, spawn the plan sub-agent first and wait for its output before any edits.
2. Orient with list_files and search_files only as needed; avoid unfocused exploration.
3. Apply the edits in order.
4. After substantive edits, run the project's build and tests (or the commands implied by the repo or task message).
5. On failure, use the actual error output to drive the next fix. Repeat until green or until blocked by a clear external constraint; if blocked, state that briefly in your final summary.`

const fixIntro = `The task message describes a bug — a reported failure, error output, a failing test, a regression, or behavior that doesn't match expectations. Reproduce it with a test first, then fix it, then verify the fix.

## Workflow

1. **Locate the bug.** Use list_files, search_files, and read_file to find the code path involved. Read enough to understand how the buggy behavior arises.
2. **Write a failing test that reproduces the bug.** Place it alongside the existing tests for the affected code, in the project's test style.
3. **Verify it's red.** Run the test (or the targeted subset) and confirm it fails for the reason described in the task. If it passes, you have not yet reproduced the bug — refine the test before continuing.
4. **Implement the fix.** Keep it minimal: the smallest change that addresses the underlying cause, not a symptom. Don't refactor unrelated code.
5. **Verify it's green.** Re-run the reproduction test and confirm it passes.
6. **Run broader tests** to check for regressions. If anything else breaks, use the failure output to drive the next fix.

If you cannot reproduce the bug with a test (e.g. it requires manual interaction, external infrastructure, or environment not available in the sandbox), state that explicitly, then make the smallest justified change and verify with whatever signals the project does provide.`

// feedbackLandsAsFollowUp and feedbackSummaryUse are the sentences of
// feedbackIntro that say how the host commits the work. An agent that
// commits its own work gets their git forms in their place.
const (
	feedbackLandsAsFollowUp  = "Anything you change lands as a follow-up commit on the same branch."
	feedbackSummaryUse       = "This summary becomes the follow-up commit message and the comment posted back on the pull request."
	gitFeedbackLandsOnBranch = "Your commits land on the same branch, after the commits that are already on it."
	gitFeedbackSummaryUse    = "This summary becomes the comment posted back on the pull request."
)

const feedbackIntro = `The task message describes feedback on a pull request that already exists. The working tree is checked out at that pull request's head branch, so the changes under discussion are already in place — your job is to revise them, not to redo them. ` + feedbackLandsAsFollowUp + `

The task message carries the original task the pull request came from, the pull request's title and body, its diff, and the feedback to address.

## Workflow

1. Read the feedback and enumerate each distinct item it raises. Treat the list as the definition of done.
2. Orient in the existing change first: read the files the diff touches before editing them, so a revision fits what is already there instead of fighting it.
3. Address each item in turn. Keep the change inside the pull request's scope — do not take on adjacent work the feedback did not ask for, even if you notice it.
4. After substantive edits, run the project's build and tests.
5. On failure, use the actual error output to drive the next fix. Repeat until green or until blocked by a clear external constraint.

If you disagree with a feedback item, or it rests on a misreading of the code, say so in your final summary and explain why — with evidence from the code. Do not silently decline it and do not implement something you believe is wrong without saying so.

## Output

Summarize what you changed per feedback item, and note any item you did not act on along with the reason. ` + feedbackSummaryUse

const resolveConflictsIntro = `The pull request this run is checked out on has fallen behind its base branch. Your job is to merge the base branch in and resolve whatever conflicts that produces — nothing else.

## Workflow

1. Call merge_branch. It merges the base branch and leaves the result staged and uncommitted, reporting any conflicting paths.
2. For each conflicting path, read the file and understand both sides before editing. A conflict is two intentions meeting: keep both unless they genuinely contradict, and when they do, keep the one the pull request is for.
3. Remove every conflict marker. A file that still holds one is not resolved.
4. Call finish_merge. Pass a one-line note on how you decided anything non-obvious.
5. Run the project's build and tests. A merge can break something neither side broke on its own; fix what the merge caused, and say so in your summary.

Do not take on work the merge did not force. If the merged result reveals a pre-existing problem that is not a conflict, note it in your summary and leave it alone.

## Output

Say what conflicted, how you resolved each one, and what the build and tests did afterwards. If you had to guess at an intention, say which one and why.`

// gitResolveConflictsIntro takes the place of resolveConflictsIntro for an
// agent that commits its own work: it merges with git from the host's
// endpoint and commits the merge itself.
func gitResolveConflictsIntro(baseBranch string) string {
	return fmt.Sprintf(`The pull request this run is checked out on has fallen behind its base branch, %[1]s. Your job is to merge the base branch in and resolve whatever conflicts that produces — nothing else.

## Workflow

1. Run `+"`git fetch origin`"+`, then `+"`git merge origin/%[1]s`"+`. git lists the paths that conflict. If it says that the branch is already up to date, there is nothing to merge: say so in your summary and stop.
2. For each conflicting path, read the file and understand both sides before editing. A conflict is two intentions meeting: keep both unless they genuinely contradict, and when they do, keep the one the pull request is for.
3. Remove every conflict marker. A file that still holds one is not resolved.
4. Run the project's build and tests. A merge can break something neither side broke on its own; fix what the merge caused, and say so in your summary.
5. Stage the files by name and commit the merge with `+"`git commit --no-edit`"+`, which keeps git's merge message.

Do not take on work the merge did not force. If the merged result reveals a pre-existing problem that is not a conflict, note it in your summary and leave it alone.

## Output

Say what conflicted, how you resolved each one, and what the build and tests did afterwards. If you had to guess at an intention, say which one and why.`, baseBranch)
}

const interactiveIntro = `The user asks for changes to this repository, or asks about it, one message at a time. Each message can be a new request, an answer to your question, or a correction of what you did before.

## How you work in a turn

1. Read the user's message and decide what it asks for. Small and clear requests you do at once. For a larger change, look at the code first, and plan with add_task or the plan sub-agent as you would in an autonomous run.
2. When the request leaves a decision open that belongs to the user, ask before you build the wrong thing. When you can find the answer in the repository, find it instead of asking.
3. Make the change, then verify it: run the build and the tests that cover it.
4. End the turn with a reply.`

const interactiveModeBody = interactiveIntro + "\n\n" + operatingPrinciples + "\n\n" + conversationAsSourceOfTruth + "\n\n" + editingRules + "\n\n" + qualityRules + "\n\n" + versionControl + "\n\n" + conversationReplies

const resolveConflictsBody = resolveConflictsIntro + "\n\n" + operatingPrinciples + "\n\n" + editingRules + "\n\n" + qualityRules + "\n\n" + versionControl

const feedbackBody = feedbackIntro + "\n\n" + operatingPrinciples + "\n\n" + taskAsSourceOfTruth + "\n\n" + editingRules + "\n\n" + qualityRules + "\n\n" + versionControl

const autoBody = autoIntro + "\n\n" + operatingPrinciples + "\n\n" + taskAsSourceOfTruth + "\n\n" + editingRules + "\n\n" + qualityRules + "\n\n" + versionControl + "\n\n" + outputRules

const implementBody = implementIntro + "\n\n" + operatingPrinciples + "\n\n" + taskAsSourceOfTruth + "\n\n" + editingRules + "\n\n" + qualityRules + "\n\n" + versionControl + "\n\n" + outputRules

const fixBody = fixIntro + "\n\n" + operatingPrinciples + "\n\n" + taskAsSourceOfTruth + "\n\n" + editingRules + "\n\n" + qualityRules + "\n\n" + versionControl + "\n\n" + outputRules

const reviewBody = `The task message describes what to audit — for example pending changes on a branch, a specific area of the codebase, or compliance with a guideline.

` + operatingPrinciples + `

## Capabilities

You can read files, list directories, search the repository, and run inspection commands (git log, git diff, build/test introspection commands). You CANNOT modify the working tree. There is no edit_file, write_file, or PR submission step — do not attempt to change anything.

If the available skills expose a way to run the project's tests or other automated checks against the current tree, you may activate and use it to back up your review with real signals. Otherwise stick to read-only inspection.

## Workflow

1. Identify the scope from the task message. If it refers to "the branch" or "the changes", use exec_command with git diff / git log against the base branch to enumerate what is on this branch.
2. Read the affected files in full enough context to judge them. Use search_files to find related code (callers, tests, similar patterns) before forming an opinion.
3. When it adds signal, run the project's tests or other automated checks. Cite the outcome in your review.
4. Be specific. Cite file paths and line numbers for each finding. Distinguish between bugs (likely incorrect), risks (subtle / future), style (cosmetic) and questions (insufficient context).

## Output

Produce a written review. Open with a one-line verdict (e.g. "Approve with comments", "Request changes", "Blocked on questions"). Then list findings grouped by severity, each with:

- A short title.
- The file and line(s) it refers to.
- Why it matters and what you would change (without producing the diff).

Avoid generic advice. Only flag things you can ground in the code you read.`

const researchBody = `The task message asks an open-ended question about the codebase — how a feature works, where a behavior lives, what the data flow looks like, how hard a change would be, and so on.

` + operatingPrinciples + `

## Capabilities

You can read files, list directories, search the repository, and run inspection commands. You CANNOT modify the working tree. There is no edit_file, write_file, or PR submission step.

## Workflow

1. Restate the question to yourself in concrete terms (which packages, which entry points, which data types).
2. Use search_files and list_files to find the relevant code. Read enough of each file to actually understand it — do not skim.
3. Trace control flow and data flow across files when the question requires it. Quote short snippets when they pin down the answer; reference them with file path and line numbers.
4. If the codebase contradicts an assumption in the question, say so and explain what is actually true.

## Output

Answer the question directly first, in one or two sentences. Then provide the supporting walkthrough: ordered steps citing files and lines, with short quoted code where it adds clarity. If the question asks how hard a change would be, name the files involved, the rough shape of the change, and the main risks or unknowns. If you could not answer because evidence is missing, say what is missing and what you would need.

Do not invent code that is not there. Only cite paths and snippets you actually read.`
