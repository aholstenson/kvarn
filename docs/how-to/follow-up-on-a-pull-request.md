# Follow up on a pull request

A job that opened a pull request is finished, but the review that follows is
not. `kvarn jobs start --pr-ref` continues work on an **existing** PR: it clones
that PR's head branch, runs the agent with your prompt as the task, pushes a
follow-up commit to the same branch, and posts a comment. No second PR is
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

## Keeping the title and description current

A squash merge uses the pull request title and description as its commit
message. If they still describe the first attempt, the changes that review asked
for are missing from history. Thus, after a follow-up commit, kvarn revises the
title and description of a pull request it opened, so they describe the whole
pull request as it is now.

The revision keeps all text that is still correct and changes only what the
commit made wrong. The follow-up commit message and the comment still describe
only the follow-up.

kvarn does not overwrite text that a person wrote:

| Case | What kvarn does |
| --- | --- |
| A person opened the PR | It does not change the title or the description. |
| A person edited the title or the description | It does not change the edited field. It can still revise the other field. The comment tells which field it did not change. |
| A person edits the text while the revision runs | It reads the PR again before it writes, and does not change an edited field. |
| The commit only merged the base branch | It does not change the text, because the merge adds nothing that the text describes. |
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

The agent merges the base branch into the pull request's head branch, resolves
what conflicted, and the pull request gains **one merge commit** with the head
and the base as its two parents — so the forge sees a genuine merge, not a
squashed copy of one.

Asking for a merge *and* a change in one job works, and lands two commits: the
merge first, then everything the agent did afterwards. Any write mode on a pull
request can merge, so the wording of the prompt is enough — the mode only
changes the instructions the agent starts from:

```sh
kvarn jobs start my-project --pr-ref 1234 \
  "merge in the latest master, then fix the empty-input crash"
```

What to expect:

| | |
| --- | --- |
| The base branch is a snapshot | The merge is against the base tip as it stood when the job started. If the base moves again during the run, the pull request may still be behind on landing. |
| One merge per job | Run the job again to merge again. |
| Validation still gates the push | A merge can break a build neither branch broke on its own. The agent gets its retries to fix that; a run still red when they run out fails and pushes nothing, merge included. |
| An unfinished merge fails the job | If the agent leaves conflicts half-resolved, nothing is pushed. |
| Fork pull requests are refused | The base branch lives in another repository — the same reason a fork cannot be continued at all. |
| Submodules are refused | A merge that moves a submodule pointer fails the job rather than pushing a merge missing part of itself. |

If the merge base lies deeper than the job's clone depth, kvarn completes the
clone's history before merging rather than merging against history it does not
hold. On a large repository that first job is slower.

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
