package coding

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	v1 "github.com/aholstenson/kvarn/gen/kvarn/v1"
	"github.com/aholstenson/kvarn/internal/agent"
)

// Bounds of the commit style sample in the system prompt. The subjects come
// from the repository, so a long history or a long subject must not make the
// prompt grow without limit.
const (
	gitStyleMaxSubjects     = 15
	gitStyleMaxSubjectRunes = 100
)

// Bounds of the status that a commit reminder shows. The agent can run git
// status itself; the reminder only has to show that there is work left and
// where.
const (
	commitReminderMaxLines = 30
	commitReminderMaxBytes = 4000
	// workspaceStatusMaxOutput is what the runner returns of the status. It
	// is larger than the reminder shows, so that the count of lines left out
	// is correct for most workspaces.
	workspaceStatusMaxOutput = 64 << 10
	workspaceStatusTimeout   = 30
)

// chatVersionControl is the version control section of a conversation whose
// agent commits its own work. It takes the place of versionControl, which
// forbids every git write.
func chatVersionControl(git *agent.GitWork) string {
	return gitVersionControl(git, gitWording{
		delivery:  "When the user submits, kvarn checks your commits and delivers them as they are.",
		merge:     "To bring in its changes, run `git fetch origin` and then `git merge origin/%[1]s`. Resolve the conflicts, run the build and the tests, and commit the merge.",
		noHead:    "There is no pull request yet. The first submit opens one, so there is no head branch on origin yet.",
		push:      "the user submits the work, and kvarn pushes it.",
		leftovers: "At the end of a turn, commit what belongs to the work. If changes are not committed when the user submits, kvarn commits them as one more commit with a general message.",
	})
}

// batchVersionControl is the version control section of a batch run whose
// agent commits its own work. A batch run has no user and no turns: kvarn
// delivers the commits when the run ends.
func batchVersionControl(git *agent.GitWork) string {
	return gitVersionControl(git, gitWording{
		delivery:  "When the run ends, kvarn checks your commits and delivers them as they are.",
		merge:     "Merge it only when the task needs its changes: run `git fetch origin` and then `git merge origin/%[1]s`, resolve the conflicts, run the build and the tests, and commit the merge.",
		noHead:    "There is no pull request yet. kvarn opens one when the run ends, so there is no head branch on origin yet.",
		push:      "kvarn pushes your commits when the run ends.",
		leftovers: "Before you finish, commit what belongs to the work. If kvarn reports failed validation steps after that, fix them and commit the fixes. If changes are not committed when the run ends, kvarn commits them as one more commit with a general message.",
	})
}

// gitWording holds the lines of the version control section that differ
// between a chat and a batch run. merge is a format with the base branch as
// its argument.
type gitWording struct {
	delivery  string
	merge     string
	noHead    string
	push      string
	leftovers string
}

// gitVersionControl renders the version control section of an agent that
// commits its own work.
func gitVersionControl(git *agent.GitWork, w gitWording) string {
	var sb strings.Builder
	sb.WriteString("## Version control\n\nYou commit your own work with git in this workspace. ")
	sb.WriteString(w.delivery)
	sb.WriteString(`

- Commit as you work. Make one commit for each logical change, when that change is complete and its build and tests pass. Do not keep all the work for one commit at the end, and do not put unrelated changes in one commit.
- Stage files by name (git add <files>). Do not commit temporary files or build output.
`)
	writeStyleSample(&sb, git.RecentCommits)
	sb.WriteString("- Do not change user.name or user.email in the git config. kvarn sets the commit author, and it refuses commits by another author.\n")
	fmt.Fprintf(&sb, "- `git fetch origin` gets the newest branches through kvarn. The base branch is origin/%s. ", git.BaseBranch)
	fmt.Fprintf(&sb, w.merge, git.BaseBranch)
	sb.WriteString(" Commit your own work before you merge, so that the merge commit does not hold it. Do not rebase your work onto the base branch.\n")
	// The guest clone is shallow, and kvarn deepens only its own copy, so a
	// merge base older than the guest's history is missing until the agent
	// fetches more of it.
	sb.WriteString("- This clone has only part of the history. If git says that it cannot find a merge base, or refuses to merge unrelated histories, run `git fetch --deepen=200 origin` (repeat if necessary) or `git fetch --unshallow origin`, then merge again. Never use --allow-unrelated-histories.\n")
	if git.HeadBranch != "" {
		fmt.Fprintf(&sb, "- The pull request's branch is origin/%s. Never amend, rebase, reset or otherwise rewrite commits that are already on origin/%s: the pull request holds them, and kvarn refuses a history that does not contain them. You can change commits that are not on origin/%s yet.\n", git.HeadBranch, git.HeadBranch, git.HeadBranch)
	} else {
		fmt.Fprintf(&sb, "- %s\n", w.noHead)
	}
	fmt.Fprintf(&sb, "- Do not run git push. It does not work here, and it is not necessary: %s\n", w.push)
	sb.WriteString(`- Do not use Git LFS. kvarn cannot deliver LFS objects, so it refuses a commit that adds or changes an LFS file.
- Sub-agents do not commit. When a sub-agent changes files, examine the changes and commit them yourself.
`)
	fmt.Fprintf(&sb, "- %s\n", w.leftovers)
	sb.WriteString("- If a git command fails, read the error and fix the cause. Do not use force options to get around a refusal.")
	return sb.String()
}

// writeStyleSample writes the recent commit subjects as a style sample, or
// tells the agent how to find the style when there are none.
func writeStyleSample(sb *strings.Builder, subjects []string) {
	var lines []string
	for _, s := range subjects {
		if s = promptLine(s, gitStyleMaxSubjectRunes); s != "" {
			lines = append(lines, s)
		}
		if len(lines) == gitStyleMaxSubjects {
			break
		}
	}
	if len(lines) == 0 {
		sb.WriteString("- Write commit messages in the style of this repository. Run git log --oneline -n 20 to see it.\n")
		return
	}
	sb.WriteString("- Write commit messages in the style of this repository. The subjects of recent commits, newest first:\n")
	for _, l := range lines {
		fmt.Fprintf(sb, "  - %s\n", l)
	}
}

// promptLine makes s one line of at most limit runes: control characters
// become spaces, so a subject cannot add lines or sections to the prompt.
func promptLine(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:limit-1])) + "…"
}

// conversationRulesWriteGit takes the place of conversationRulesWrite when the
// agent commits its own work.
const conversationRulesWriteGit = `- Your commits and changes stay in the workspace from turn to turn. Nothing is delivered until the user submits the work: kvarn then runs the project's validation, checks your commits and opens or updates a pull request. Do not try to push or open a pull request yourself.`

// CommitReminder is the message that asks a chat agent to commit the
// changes that are left at the end of a turn. status is short git status
// output. merging is true when a merge is in progress and not committed:
// the message then asks the agent to commit the merge as a merge, because
// the host would otherwise deliver the merged changes as an ordinary
// commit.
//
// It goes into the transcript as a user message, because only a user message
// makes the model take another step. The brackets and the opening words mark
// it as a message from kvarn, as the notices about cut-short turns are
// marked, so the agent does not take it as a new request from the user.
func CommitReminder(status string, merging bool) string {
	return commitReminder("not from the user. The turn is about to end", status, merging,
		"Then end the turn with one short line about what you committed. The user already has your previous reply, so do not repeat it.")
}

// RunCommitReminder is CommitReminder for a batch run: the message that asks
// the agent to commit the changes that are left when it would finish. A batch
// run has no user and no turns, so the message names neither.
func RunCommitReminder(status string, merging bool) string {
	return commitReminder("not part of the task. The run is about to end", status, merging,
		"Then finish with one short line about what you committed.")
}

func commitReminder(opening, status string, merging bool, closing string) string {
	var sb strings.Builder
	sb.WriteString("[Automatic message from kvarn, ")
	sb.WriteString(opening)
	if merging {
		sb.WriteString(", and a merge is in progress that is not committed")
	} else {
		sb.WriteString(", and the workspace has changes that are not committed")
	}
	if strings.TrimSpace(status) != "" {
		sb.WriteString(":\n\n")
		sb.WriteString(capStatus(status))
		sb.WriteString("\n\n")
	} else {
		sb.WriteString(". ")
	}
	if merging {
		sb.WriteString("Finish the merge now: resolve every conflict, run the build and the tests, stage the files by name and commit the merge with `git commit --no-edit`. If you do not want the merge, run `git merge --abort`. Do not commit the merged changes as an ordinary commit. After that, commit other changes that belong to the work. ")
	} else {
		sb.WriteString("Commit the changes that belong to the work now, in logical commits with messages in the style of this repository. Remove files that must not be delivered, such as temporary files. ")
	}
	sb.WriteString(closing)
	sb.WriteString("]")
	return sb.String()
}

// capStatus limits status to what a reminder shows.
func capStatus(status string) string {
	lines := strings.Split(strings.TrimRight(status, "\n"), "\n")
	var kept []string
	size := 0
	for _, l := range lines {
		if len(kept) == commitReminderMaxLines || size+len(l)+1 > commitReminderMaxBytes {
			break
		}
		kept = append(kept, l)
		size += len(l) + 1
	}
	out := strings.Join(kept, "\n")
	if left := len(lines) - len(kept); left > 0 {
		out += fmt.Sprintf("\n... and %d more (run git status to see all)", left)
	}
	return out
}

// commits reports whether the agent of this conversation commits its own
// work: the run carries GitWork and its mode writes changes. Only the parent
// agent commits; sub-agents never do.
func (c *codingConversation) commits() bool {
	return c.agentCtx != nil && c.mode != nil && c.mode.commitsWith(c.agentCtx.GitWork)
}

// workspaceStatusScript prints whether a merge is in progress as the line
// "kvarn-merge yes" or "kvarn-merge no", then the short git status. The
// marker comes first, so a status that is cut at the output limit keeps it.
// A merge can have nothing to show in the status, for example a merge that
// changes no file, so the status alone does not show it.
const workspaceStatusScript = `if git rev-parse -q --verify MERGE_HEAD >/dev/null; then echo 'kvarn-merge yes'; else echo 'kvarn-merge no'; fi
exec git --no-optional-locks status --porcelain=v1 --untracked-files=normal`

// workspaceStatus returns the short git status of the workspace, empty when
// everything is committed, and whether a merge is in progress. It runs as
// the agent's own user, so the git objects and files it can touch stay
// usable by the agent's git. It takes no optional locks, so it never writes
// the index while the agent's git could use it.
func (c *codingConversation) workspaceStatus(ctx context.Context) (status string, merging bool, err error) {
	if c.toolkit == nil || c.toolkit.runner == nil {
		return "", false, fmt.Errorf("no runner to read the workspace")
	}
	resp, err := c.toolkit.runner.Exec(ctx, &v1.ExecRequest{
		Command:        "sh",
		Args:           []string{"-c", workspaceStatusScript},
		WorkingDir:     c.toolkit.workingDir,
		TimeoutSeconds: workspaceStatusTimeout,
		MaxOutputBytes: workspaceStatusMaxOutput,
	})
	if err != nil {
		return "", false, err
	}
	if resp.TimedOut {
		return "", false, fmt.Errorf("git status took longer than %d seconds", workspaceStatusTimeout)
	}
	if resp.ExitCode != 0 {
		return "", false, fmt.Errorf("git status (exit %d): %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}
	// A login shell can print before the script does, so the status starts
	// after the marker line and not at the start of the output.
	lines := strings.Split(resp.Stdout, "\n")
	for i, l := range lines {
		switch strings.TrimSpace(l) {
		case "kvarn-merge yes", "kvarn-merge no":
			status = strings.TrimRight(strings.Join(lines[i+1:], "\n"), "\n")
			return status, strings.TrimSpace(l) == "kvarn-merge yes", nil
		}
	}
	return "", false, fmt.Errorf("git status: unexpected output %q", strings.TrimSpace(resp.Stdout))
}
