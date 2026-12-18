# Work in a chat

A chat (`kvarn chat start`) is an agent session that stays open while you talk
to it. The agent works in its own VM, turn by turn, and nothing leaves the VM
until you submit. This guide tells how the agent records its work with git, how
to bring new changes of the base branch into a long chat, and what a submit
delivers.

The commands of the chat are in the [CLI reference](../reference/cli.md#kvarn-chat).

## How the agent uses git

In a chat whose mode delivers changes, the agent commits its own work with git.
The default mode delivers changes. A mode that does not deliver changes, such
as a review, makes no commits.

- **It commits as it works.** The agent makes one commit for each logical
  change, when the build and the tests of that change pass. It stages files by
  name and does not commit temporary files or build output.
- **It uses the commit style of the repository.** The agent gets the subjects
  of recent commits on the base branch as a sample, and writes its messages in
  the same style.
- **It commits as the project's commit author.** kvarn sets the author name
  and email in the VM from `commit_author_name` and `commit_author_email` in
  [`forges.toml`](../reference/forges-toml.md). The agent does not change them.
- **It cannot push.** You submit the work, and kvarn pushes it.
- **`git fetch origin` gets the newest branches.** `origin` in the VM is a
  read-only git endpoint that the host serves. A fetch first brings the
  branches up to date from the forge, at most one time in 10 seconds. The
  VM sees these branches:
  - the base branch of the chat,
  - the head branch of the chat's pull request, when the chat has one,
  - the project's default branch.

  Other branches are hidden, unless the operator turns on
  [`allow_all_branches`](#allow-more-for-trusted-projects).

The commits stay in the VM from turn to turn. At the end of each turn the host
copies them into the chat's durable clone on the host, so a suspend, a resume
or a restart of the orchestrator keeps them.

## Start a chat on a branch or a pull request

```sh
kvarn chat start my-project "Add rate limits to the upload endpoint"
kvarn chat start my-project --branch release-2.4 "Fix the date parsing bug"
kvarn chat start my-project --pr-ref 1234 "Handle the review comments"
```

- Without `--branch` or `--pr-ref`, the chat starts from the project's default
  branch. The first submit opens a pull request. Each submit after that adds
  commits to the same pull request.
- With `--branch`, the chat starts from that branch, and the pull request
  targets it.
- With `--pr-ref`, the chat works on the head branch of an existing pull
  request. Each submit adds commits to that pull request. Use this to merge new
  changes of the base branch into a pull request that exists. A pull request
  from a fork is refused, because its head branch is not in the repository.

## Merge new base branch changes into a long chat

A chat can stay open for days. In that time, other people merge changes into
the base branch, and the chat's work can conflict with them. Ask the agent to
merge the base branch:

```
Merge the newest main into the branch and resolve the conflicts.
Keep the behavior of both sides.
```

The agent then does these steps:

1. It runs `git fetch origin` to get the newest base branch.
2. It runs `git merge origin/<base>`. It does not rebase its work.
3. It resolves the conflicts.
4. It runs the build and the tests.
5. It commits the merge.

The VM has a shallow clone. When git cannot find a merge base, the agent
fetches more history (`git fetch --deepen=200 origin` or
`git fetch --unshallow origin`) and merges again.

The merge arrives on the forge as a real merge commit, with your work and the
base branch as its two parents. The commits of other people that the merge
brings in are not checked against the chat's commit author.

Merge as often as necessary. Merge before you submit when the pull request
shows conflicts with the base branch.

## Submit the work

Type `/submit` in the chat, or run:

```sh
kvarn chat submit <session-id>
```

The submit does these steps:

1. **Commit reminder.** When the workspace has changes or a merge that are not
   committed, the agent gets one turn to commit them. The chat shows this turn as an
   automatic message from kvarn. When the session's budget is spent, kvarn
   skips this turn, and the changes go into one more commit (see below).
2. **Validation.** The project's validation steps run. When a required step
   fails, the agent gets a turn to fix it and commits the fix.
   `max_validation_retries` in
   [`projects.toml`](../reference/projects-toml.md#interactive-sessions) sets
   how many fix turns it gets.
3. **Commit checks.** kvarn checks the history and the new commits. See
   [Why a submit is refused](#why-a-submit-is-refused).
4. **Summary.** The agent writes the title and the description of the pull
   request.
5. **Delivery.** kvarn pushes the commits and opens or updates the pull
   request.

### What a submit delivers

| The agent's work | What the forge gets |
| --- | --- |
| Commits, and nothing left uncommitted | The agent's commits, unchanged. |
| Commits, and changes that are not committed | The agent's commits, unchanged, and one more commit titled `Apply remaining agent changes` with the changes that were left. |
| No commits | One commit with all the changes. Its message is the title and the description from the summary. |

A merge commit of the agent stays a merge commit. The summary always becomes
the title and the description of a new pull request.

When kvarn makes a commit of its own (the commit of the remaining changes, or
the one commit), it puts that commit into the agent's history in the VM. The
agent continues from the commit that the forge has, and nothing is left to
commit.

After the first submit opens a pull request, the agent sees its branch as
`origin/<branch>`. The agent must not rewrite the commits on that branch,
because the pull request holds them.

### Revise the text of a pull request

After a submit adds commits to a pull request, the agent revises the title and
the description of the pull request, so that they describe the whole change.
It does this only for text that kvarn wrote and that nobody changed since. A
chat started with `--pr-ref` on a pull request that a person opened never
changes its text. See
[Keeping the title and description current](follow-up-on-a-pull-request.md#keeping-the-title-and-description-current).

To let one submit revise the text also when a person wrote or edited it, use
`--pr-text`, or type `/submit pr-text` in the chat:

```sh
kvarn chat submit <session-id> --pr-text
```

- The agent revises the current text. It keeps all text that is still correct
  and changes what the work made wrong or incomplete, for example a migration
  number in the instructions. It does not replace the text with a new summary.
- The operator's footer goes under the revised description.
- The follow-up comment and the result of the submit say that kvarn replaced
  the text at the user's request.
- After the revision, kvarn records the text as its own. Later submits without
  `--pr-text` revise it again, but only while nobody edits it.
- When a person edits the text while the agent revises it, kvarn writes
  nothing.

The submit does not revise the text, and its result says so, when:

| Case | Why |
| --- | --- |
| The session's budget is spent | The revision is a model call. Raise the budget and submit again. |
| The delivery had to retry before it revised the text, for example because the push failed | Only the first attempt of a delivery can ask the agent. The commits are delivered, but the text is not revised. Submit again with `--pr-text` after the next change. |
| `update_on_follow_up` is `false` | The operator turned the revision off in [`forges.toml`](../reference/forges-toml.md#pull-request-content) or [`projects.toml`](../reference/projects-toml.md#pull-request-content). |

When the submit opens a new pull request, `--pr-text` changes nothing: kvarn
writes the title and the description of a new pull request from the summary.

### Why a submit is refused

kvarn refuses the commits in these cases:

| Cause | What it means |
| --- | --- |
| An unfinished git operation | A merge, cherry-pick, revert, rebase or `git am` is in progress in the VM. For a merge, its result would otherwise go to the forge as one ordinary commit that holds all the changes of the merged branch. The agent must commit the merge (`git commit --no-edit`) or stop it (`git merge --abort`). |
| A delivered commit is missing | The agent rewrote history (amend, rebase or reset), and a commit that an earlier submit delivered is no longer in the history of `HEAD`. The forge refuses such a push. |
| Another author or committer | A commit has an author or a committer that is not the project's commit author. Another identity hides who made the commit. |
| A submodule change | A commit adds, removes or moves a submodule (a gitlink). kvarn cannot check the commit that a gitlink points to. |
| A Git LFS file | A commit adds or changes a Git LFS pointer file. The LFS objects stay in the VM and never reach the LFS server. |

For each cause, the agent first gets one fix turn. The chat shows it as an
automatic message from kvarn, with the commits and the reasons. The agent can
change only the commits that are not on the forge yet. Then kvarn checks again.
When the problem is still there, the submit stops with a message such as:

```
Submit refused: kvarn does not accept these commits:
- 3f2a9c81d0e4 "Add the vendored client": adds the submodule "vendor/client"
```

Then do one of these:

- **Ask the agent to fix it.** Tell the agent what to change, for example to
  remove the submodule change from its unpushed commits. Then submit again.
- **Ask the operator to allow it.** Submodule changes and other identities are
  options. See [Allow more for trusted projects](#allow-more-for-trusted-projects).
- **For a Git LFS file, change the work.** No option allows Git LFS. Ask the
  agent to remove the file, or to commit it as a normal file.

When the session's budget is spent, the agent gets no fix turn, and the submit
is refused at once. [Raise the budget](control-job-costs.md#budget-an-interactive-session)
and submit again.

### Other ways a submit can end

| Message | What to do |
| --- | --- |
| `Submit stopped: the agent did not finish committing its changes` | The commit reminder turn did not end with a reply: the agent asked a question, or the turn was interrupted. Answer the agent, then submit again. |
| `Submit stopped: required validation steps failed` | The fix turns did not make the validation pass. Ask the agent to fix the failures, then submit again. |
| `Submit failed: the newest work could not be stored: ...` with `the commits are larger than the export limit` | The new commits are larger than `max_export_size`. Ask the operator to raise it in [`orchestrator.toml`](../reference/orchestrator-toml.md#guest_git). |
| `Nothing new to submit` | The agent made no commits and no changes since the last submit. |

## Allow more for trusted projects

kvarn refuses some git work by default, because it cannot verify that work for
you. An operator can allow it for every project on the host, or for one
project. These options are off by default:

| Key | When it is on |
| --- | --- |
| `allow_submodule_changes` | kvarn accepts commits that add, remove or move a submodule. |
| `allow_other_identities` | kvarn accepts commits with any author and committer. |
| `allow_all_branches` | `git fetch origin` in the VM gets every branch of the repository. |

To allow an option for every project on the host, set it in the `[guest_git]`
section of [`orchestrator.toml`](../reference/orchestrator-toml.md#guest_git):

```toml
[guest_git]
allow_submodule_changes = true
```

To allow an option for one project, set it in
[`[projects.<name>.guest_git]`](../reference/projects-toml.md#projectsnameguest_git)
in `projects.toml`:

```toml
[projects.my-project.guest_git]
allow_all_branches = true
```

The project value wins when both files set a key. Thus a project can also set
`false` to refuse an option that the host allows:

```toml
[projects.untrusted-project.guest_git]
allow_submodule_changes = false
```

Turn on an option only for work that you trust:

- A gitlink can point to any commit, in any repository, and the pull request
  does not show what that commit contains.
- Another identity hides who made a commit.
- Each branch that the VM can fetch is more code and history that the agent
  can read.

No option allows Git LFS.
