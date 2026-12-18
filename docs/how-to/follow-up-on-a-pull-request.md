# Follow up on a pull request

A job that opened a pull request is finished, but the review that follows is
not. `kvarn jobs start --pr-ref` continues work on an **existing** PR: it clones
that PR's head branch, runs the agent with your prompt as the task, pushes the
agent's commits to the same branch, and posts a comment. No second PR is
opened. If kvarn opened the PR, the title and description are revised to match
the new code; see
[Keeping the title and description current](#keeping-the-title-and-description-current).

```sh
kvarn jobs start my-project --pr-ref 1234 "Handle the empty-input case and add a test for it"
```

Continuing a pull request is not a separate command, because it is not a
separate kind of work: the same job, run against a starting point that already
exists. Without `--pr-ref` the same command clones a branch and opens a new PR.
Everything else — modes, cost caps, watching, cancelling, retrying, the queue —
behaves the same either way.

## The PR reference

`--pr-ref` is in the forge's own format. For GitHub that is the PR number; Kvarn
itself treats it as opaque, and each forge interprets it.

## What the agent is given

The run's task is a context pack: the original task (omitted if that session has
been pruned), the current pull request, a best-effort diff (capped at 256 KiB),
and your prompt. The session stores your raw prompt, so `GetSession` shows what
was actually asked rather than the assembled pack.

`--pr-ref` selects the `feedback` mode by default, and nothing more: `--mode`
overrides it if you want, say, a `review` pass over the PR instead. Cost caps
and validation retries come from whichever mode ends up running — see
[Control job costs](control-job-costs.md):

```toml
[projects.my-project.jobs.feedback]
max_cost_usd = 3.0
```

## What the job pushes

The agent commits its own work with git in its VM, the same way as in a chat
(see [Work in a chat](work-in-a-chat.md#how-the-agent-uses-git)). It commits as
it works, in the commit style of the repository, as the project's commit
author. The VM's `origin` is a read-only git endpoint that the host serves, so
`git fetch origin` gets the base branch and the pull request's branch. Only
the host pushes.

After validation passes, kvarn takes the agent's commits out of the VM and
checks them:

- The history must contain the commit the job started from. The delivery puts
  the agent's commits on top of it.
- Each new commit must pass the commit checks of the project's
  [`[guest_git]`](../reference/orchestrator-toml.md#guest_git) options: the
  author and committer are the commit author, and no commit changes a
  submodule or adds a Git LFS file.
- No git operation may be in progress: a merge that is not committed, or a
  cherry-pick, revert, rebase or `git am` that stopped. The result of a merge
  that is not committed would otherwise go to the forge as one ordinary commit
  with all the changes of the base branch.
- Changes that the agent did not commit must hold no conflict markers. An
  unfinished merge leaves them.

For each kind of problem the agent gets one automatic message that tells it
what is wrong, and one more pass to fix it. Then validation runs again. If the
problem stays, the job fails and pushes nothing. The session's error tells
the reason.

What the job pushes depends on what the agent committed:

| The agent made | The job pushes |
| --- | --- |
| Commits, and nothing left uncommitted | The agent's commits, unchanged. |
| Commits, and changes that are not committed | The agent's commits, unchanged, and one more commit titled `Apply remaining agent changes`. |
| No commits | One commit with all the changes. Its message is the title and the description from the summary. |

The summary always becomes the pull request description or the comment. The
`commit_trailers` of the project go only on a commit that kvarn makes, because
kvarn does not change the agent's commits.

## Keeping the title and description current

A squash merge uses the pull request title and description as its commit
message. If they still describe the first attempt, the changes that review asked
for are missing from history. Thus, after a follow-up commit, kvarn revises the
title and description of a pull request it opened, so they describe the whole
pull request as it is now.

The revision keeps all text that is still correct and changes only what the
new commits made wrong. The comment still describes only the follow-up.

kvarn does not overwrite text that a person wrote:

| Case | What kvarn does |
| --- | --- |
| A person opened the PR | It does not change the title or the description. |
| A person edited the title or the description | It does not change the edited field. It can still revise the other field. The comment tells which field it did not change. |
| A person edits the text while the revision runs | It reads the PR again before it writes, and does not change an edited field. |
| The job only merged the base branch | It does not change the text, because the merge adds nothing that the text describes. A job counts as a merge only when all its new commits are merges and nothing is left uncommitted. |
| The revision or the forge update fails | It keeps the current text. The run still completes, because the commit is already pushed. |

The session store is the record of which text kvarn wrote. Each follow-up moves
this record to its own session, so a PR that stays active keeps it. When
[retention](#session-history) has pruned every session of a PR, kvarn no
longer knows that it opened the PR, so it does not change the text.

A chat can override the first two rows for one submit, when its user asks for
it with `kvarn chat submit --pr-text`. See
[Revise the text of a pull request](work-in-a-chat.md#revise-the-text-of-a-pull-request).

To turn this off, set `update_on_follow_up = false` in a `pull_request` table of
[`forges.toml`](../reference/forges-toml.md#pull-request-content) or
[`projects.toml`](../reference/projects-toml.md#pull-request-content).

## Merging the base branch and resolving the conflicts

A pull request that has fallen behind its base branch can be brought up to date
by the same command. The `resolve-conflicts` mode exists for exactly that:

```sh
kvarn jobs start my-project --pr-ref 1234 --mode resolve-conflicts \
  "merge master and resolve the conflicts"
```

The agent runs `git fetch origin` and `git merge origin/<base>` in its VM,
resolves what conflicted, runs the build and the tests, and commits the merge.
The pull request gains **one merge commit** with the head and the base as its
two parents, so the forge sees a genuine merge, not a squashed copy of one.

Asking for a merge *and* a change in one job works: the merge commit and the
agent's other commits land together. Any write mode on a pull request can
merge, so the wording of the prompt is enough — the mode only changes the
instructions the agent starts from:

```sh
kvarn jobs start my-project --pr-ref 1234 \
  "merge in the latest master, then fix the empty-input crash"
```

What to expect:

| | |
| --- | --- |
| The base branch is what the agent fetched | The merge is against the base tip as `git fetch origin` gave it. If the base moves again during the run, the pull request may still be behind on landing. |
| Validation still gates the push | A merge can break a build neither branch broke on its own. The agent gets its retries to fix that; a run still red when they run out fails and pushes nothing, merge included. |
| An unfinished merge fails the job | If the agent does not commit a merge, or leaves conflict markers in files it did not commit, it gets one message to finish the merge. If the merge stays unfinished, nothing is pushed. |
| Fork pull requests are refused | The base branch lives in another repository — the same reason a fork cannot be continued at all. |
| Submodule changes are refused by default | A merge that brings in a submodule change fails the commit checks unless `allow_submodule_changes` is on in [`[guest_git]`](../reference/orchestrator-toml.md#guest_git). |
| Other people's commits are not checked | The commits that the merge brings in from the base branch are on `origin` already, so the identity check does not apply to them. |

kvarn completes the clone's history down to the merge base before the VM
boots, so the agent can merge without a deeper fetch. On a large repository
that first job is slower. `kvarn local job` cannot run `resolve-conflicts`,
because it has no base branch to fetch and does not commit.

## What gets rejected, and why

All of these are refused **before a session is created**, so a rejected request
leaves no trace:

| Rejection | Reason |
| --- | --- |
| No forge configured, or the ref is unreadable | Nothing to push to. |
| The PR is not open | |
| The PR head is in a fork | The head branch lives in another repository, so it is not in the clone kvarn makes; pushing to it would additionally need the maintainer-edit flag an org-scoped App installation token cannot use. |
| Another run is in flight for the same PR | Named in the error. Applies to modes that push, so two follow-up commits cannot race on one branch; two read-only runs on one PR are fine. |

Just before pushing, the PR head is re-read; if it moved underneath the run, the
run fails rather than pushing over someone else's work.

Startup reconciliation fails any session left non-terminal by a crash, so the
one-run-per-PR lock can never be stuck.

## Lineage

Continuing a pull request creates a **new session** — terminal states stay
terminal. It records `parent_session_id`, resolved by finding the oldest session
on the same PR. Nothing depends on that session still existing; retention may
have pruned it.

## Watching a run

`jobs start` prints the session ID and returns. Pass `--watch` to stream the
session to your terminal until it reaches a terminal state.

A session you did not follow at the time can be picked up later:
`kvarn jobs watch <session-id>` attaches to a run in progress, and
`kvarn jobs events <session-id>` replays the recorded history of one that has
already finished. `kvarn jobs list --pr-ref <ref>` shows every run against one
pull request, the original job and its follow-ups together.

A watcher that falls behind is disconnected rather than silently dropped, and
reconnects from the last sequence number it saw, replaying the gap from the
durable event log. That is why a slow terminal cannot produce a session
transcript with an invisible hole in it.

### Reading the stream

Each line starts with the time the event happened, in local time. Each model
call is bracketed, so it is always clear whether the run is waiting on the
model or on a tool:

```
14:02:03 [llm] step 12: calling anthropic/claude-sonnet-4-6
14:02:09 [llm] step 12: responding after 6.3s
14:02:24 [llm] step 12: done after 21.4s
14:02:24 => read_file {"path":"internal/egress/proxy/proxy.go"}
```

The time between `calling` and `done` belongs to the model. Everything after
`done`, until the next `calling`, is tool work. A failed attempt at a call is
reported while the run waits for the next one:

```
14:02:05 [llm] step 12: attempt 2/10 failed (anthropic 529), retrying in 1.2s
```

When the agent starts sub-agents, their lines are indented under the parent's.
Each run has a number, so you can tell parallel runs apart. The `finished` line
tells you which run the parent no longer waits on:

```
14:02:24 => spawn_agent explore "Audit commands and blast radius"
14:02:24 => spawn_agent explore "Audit rollout counters"
14:02:24   [explore#1] started: Audit commands and blast radius
14:02:24   [explore#2] started: Audit rollout counters
14:02:25   [llm:explore#1] step 1: calling anthropic/claude-haiku-4-5
14:02:28   explore#1 => read_file {"path":"internal/egress/proxy/proxy.go"}
14:06:36   [explore#1] finished after 4m12s, 23 steps
14:10:01   [explore#2] finished after 7m37s, 41 steps
```

The parent's next step starts only when every tool call of its step is done,
so a step that starts sub-agents waits for the slowest of them.

Retries are configured per model class in `agents.toml`; see
[agents.toml](../reference/agents-toml.md).

## Cancelling

```sh
kvarn jobs cancel <session-id> --reason "superseded by a manual fix"
```

The call cancels the job's context and returns; the run unwinds wherever it is —
queued, cloning, mid-agent — and its VM is torn down on the way out. You are not
made to wait for a VM to stop.

The outcome is `cancelled`, not `failed`, and the reason lands in the session's
message with the error left empty — a cancelled session is not an error. A
shutdown or a tripped cost cap stays a failure. A cancel that arrives after the
PR was submitted loses the race and the run is reported `completed`, because the
pull request exists.

## Session history

Sessions and their event logs are persisted by the orchestrator in SQLite at
`~/.config/kvarn/sessions.db` (`--sessions-db` to override). Terminal sessions
older than `[sessions].retention` — 30 days by default — are pruned at startup
and hourly, and their events cascade:

```toml
[sessions]
retention = "2160h"   # 90 days; "0" keeps them forever
```

Durable history covers state changes, agent messages and tool use, the start and
end of each model call and every retried attempt at one, step results, cost, the
created pull request, and VM info. Every event carries the time it happened, so
replayed history shows the same durations a live watcher saw. High-volume
telemetry — VM console output, step stdout/stderr, transfer and cache progress —
is streamed live to watchers but not persisted, and neither is the marker that a
model call has started producing output: the start and end of the call are
recorded, which is what a reader of finished history measures between.
