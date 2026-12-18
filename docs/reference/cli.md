# CLI

Every command is a subcommand of the single `kvarn` binary. They fall into four
groups:

- **Server** — `orchestrator`, run on the host with virtualization.
- **Client** — `jobs`, `chat`, `queue`, `preview`, which talk to a running orchestrator
  over HTTP and can run from anywhere that can reach it.
- **Local** — `local`, which boots a VM on this machine against the working
  directory. Same VM, same `kvarn.yml`, no orchestrator and no forge.
- **Host** — everything else, which reads and writes files on the host (config
  stores, caches, mirrors, the VM image).

Run `kvarn <command> --help` for the authoritative flag list of any command.

Commands that talk to a running orchestrator resolve `--addr` in three steps:
the flag (or `KVARN_ADDR`) if set, then the host-local control socket if one
exists, then `http://localhost:8080`. On the orchestrator's own host they
therefore need neither an address nor a key. See
[Run the orchestrator](../how-to/run-the-orchestrator.md#the-host-local-control-socket).

## `kvarn orchestrator`

Runs the orchestrator service.

| Flag | Default | Purpose |
| --- | --- | --- |
| `--addr` | `:8080` | Listen address. |
| `--model` | `coding-agent` | Model the `coding-agent` class resolves to for this invocation. |
| `--no-auth` | off | Disable API-key authentication. Local development only. Env: `KVARN_NO_AUTH`. |
| `--local-socket` | `~/.config/kvarn/orchestrator.sock` | Path of the host-local control socket. Env: `KVARN_LOCAL_SOCKET`. |
| `--no-local-socket` | off | Do not serve the host-local control socket. Env: `KVARN_NO_LOCAL_SOCKET`. |
| `--disk-image-path` | auto | VM disk image, when auto-discovery is not enough. |
| `--projects-file`, `--forges-file`, `--credentials-file`, `--secrets-file`, `--agents-file`, `--api-keys-file`, `--orchestrator-file` | `~/.config/kvarn/…` | Override individual config file paths. |
| `--sessions-db` | `~/.config/kvarn/sessions.db` | Session database path. |
| `--previews-db` | `~/.config/kvarn/previews.db` | Preview database path. Only opened when `[preview]` is configured. |
| `--jobs-dir` | `<user cache dir>/kvarn/jobs` | Clones of running jobs, and of deliveries that wait to retry. It must survive a restart for those deliveries to resume. Env: `KVARN_JOBS_DIR`. |
| `--delivery-retry-window` | `6h` | How long a delivery to the forge keeps retrying a transient failure before the job fails. Env: `KVARN_DELIVERY_RETRY_WINDOW`. |
| `--interactive-idle-suspend` | `10m` | Suspend an interactive session that has waited for input this long. A person who opens the session's preview counts as activity, the same as a message; requests that a page makes by itself do not. `0` never suspends on idle. Env: `KVARN_INTERACTIVE_IDLE_SUSPEND`. |
| `--abandoned-branch-retention` | `168h` | How long a branch stays on the forge when a delivery pushed it and then failed or was cancelled before its pull request was opened. After that the branch is deleted, but only while it still points at the commit kvarn pushed and no open pull request uses it. `0` keeps such branches. Env: `KVARN_ABANDONED_BRANCH_RETENTION`. |
| `--otel-metrics-enabled`, `--otel-exporter-endpoint`, `--otel-service-name` | off, —, `kvarn-orchestrator` | OpenTelemetry metrics export. |

Scheduler flags (`--sched-*`) mirror the `[scheduler]` table and are documented
with it in [`orchestrator.toml`](orchestrator-toml.md#flags-and-environment).

The orchestrator refuses to start without git ≥ 2.26 on `PATH`.

## `kvarn jobs start <project> <prompt>`

Starts a job. Where the run begins decides the rest of its shape, and that is
the one choice the command asks for:

- **From a branch** (the default, or `--branch`) — clone it, run the agent,
  validate, push a branch with the agent's commits, and open a pull request
  where the forge supports it.
- **From a pull request** (`--pr-ref`) — clone its head branch, run the agent
  with the prompt as the task, push the agent's commits to that same branch,
  and comment. No second PR is opened. The title and description of a PR that
  kvarn opened are revised to match, unless a person edited them.

The two are alternatives: a pull request already fixes the branch its commits
land on, so passing both is an error. See
[Follow up on a pull request](../how-to/follow-up-on-a-pull-request.md).

| Flag | Default | Purpose |
| --- | --- | --- |
| `--addr` | local socket, else `http://localhost:8080` | Orchestrator address. Env: `KVARN_ADDR`. |
| `--branch` | project default | Branch to start from. |
| `--pr-ref` | — | Continue this pull request instead of opening one, in the forge's own format — for GitHub, the PR number. |
| `--mode` | `feedback` with `--pr-ref`, else `auto` | A built-in mode or one the project's `kvarn.yml` defines. See `kvarn modes list`. |
| `--mode-spec` | — | Path to a YAML or JSON mode definition to run with, or `-` for stdin. |
| `--validation` | — | Path to a YAML or JSON file of validation steps to add to the project's own, or `-` for stdin. |
| `--attach` | — | File to send with the job, as `[DELIVERY=]PATH` (repeatable); see below. |
| `--watch` | off | Stream the session until it reaches a terminal state. Without it the session ID is printed and the command returns. |
| `--idempotency-key` | — | Makes the submission safe to retry; see below. |
| `--api-key` | — | API key. Env: `KVARN_API_KEY`. |

A mode name the orchestrator does not recognise is accepted rather than
refused: a project defines its own modes in its `kvarn.yml`, which the
orchestrator cannot read until the run has cloned the repository. A name that
still means nothing then fails that job, listing what the project does define.

`--mode-spec` supplies a definition with the request, for a run whose shape no
repository defines. The file holds the same fields a `modes:` entry does plus a
`name`, and it may `extends` a built-in or one of the project's own modes:

```yaml
name: audit
extends: review
start: pull-request
deliver: [pr-comment]
context: [pr-metadata, pr-diff]
prompt: |
  Audit this change for credential handling and egress.
```

Because the definition travels with the request, it is checked when the request
arrives — unless it extends a mode only the repository defines, which waits for
the clone like any other. That check covers where the run begins as well as the
definition's own syntax: a mode that delivers a follow-up commit or a comment
needs a pull request, so submitting it without `--pr-ref` is refused up front.
The definition is also stored on the session, so a `retry` runs the same mode and
an idempotency key reused for a different definition is refused rather than
collapsed into the first job.

Omit `deliver` or `context` to inherit the extended mode's; write `[none]` to
clear one. An empty list is refused, because a repeated field on the wire cannot
tell an empty list from an absent one and an absent one inherits.

`--validation` adds checks for this one job. The file has the shape of the
[`validation:` block](kvarn-yml.md#validation) in `kvarn.yml`, so a step can
include a [`prompt`](kvarn-yml.md#prompt-steps):

```yaml
required:
  - name: Acceptance
    prompt: Check that the export button downloads a CSV with a header row.
advisory:
  - name: Docs
    prompt: Check that the README documents the export.
```

The steps run after the project's own and follow the same rules. They can only
add checks; the project's steps always run too. A job can add at most 16 steps.
They run only when the mode runs validation. They are stored on the session, so
a `retry` runs them again, and an idempotency key reused with different steps is
refused.

`--attach` sends a file the run needs: a screenshot, a specification, a log, a
data file. A delivery before the path says where the file goes:

| Delivery | Where the file goes |
| --- | --- |
| `auto` (the default) | The VM. An image or a PDF also goes into the agent's first message, if its model accepts it; if not, it stays in the VM only. |
| `vm` | The VM only. |
| `prompt` | The first message only. |
| `both` | The VM and the first message. |

For example, `--attach prompt=brief.md --attach vm=dump.sql --attach shot.png`.
A path that contains `=` but does not start with a delivery name is read as a
path; write `./vm=x` for a file named `vm=x`.

A file in the VM is written read-only to `/home/kvarn/attachments/<file name>`
before setup runs. The directory is outside the repository, so a file becomes
part of the change only if the agent copies it in. Setup and validation steps
find the directory in `$KVARN_ATTACHMENTS_DIR`. The task message lists every
file with where it is. The agent reads a text file with `read_file` and looks
at an image or a PDF with `view_file`, which also shows files it makes itself,
such as a screenshot in `$KVARN_SCRATCH_DIR`.

A file with `prompt` or `both` must be an image, a PDF, or text of at most
256 KiB, and the agent's model must accept it. The orchestrator checks this
when the job is submitted and refuses the job if a file fails. It checks again
before the run boots its VM, in case the model configuration changed, and fails
the run if a file fails then.

A job can carry at most 20 files, 10 MiB each and 32 MiB together. The file
name must be unique within the job. The orchestrator detects each media type
from the content, and refuses an image or PDF that cannot be read as one.
Attachments are stored with the session, so a `retry` sends them again and an
idempotency key reused with different files is refused. A job with `--pr-ref`
gets only its own attachments, not those of the job that opened the pull
request. Do not attach secrets: anyone who can read the session sees the names,
and the agent reads the content.

`kvarn jobs show` lists the attachments of a job.

`--pr-ref` with a mode that delivers `new-pull-request` — `auto`, `implement`
and `fix` among them — commits onto the named pull request rather than opening a
second one.

Without an idempotency key, a client that resends a submission after a network
timeout gets a second job — a second VM, and a second pull request or a
duplicated follow-up commit. Pass `--idempotency-key` (any string up to 255
bytes, unique per submission, such as a UUID) and the orchestrator returns the
session the first request created instead of starting another job, saying so on
stdout. Keys are scoped to the project and remembered as long as the session is,
so retention eventually releases them. Reusing one key for a different prompt,
mode or starting point is an error rather than a silently dropped job.

## `kvarn jobs`

Starts, lists, inspects and manages the runs the orchestrator holds. Every
subcommand takes `--addr` and `--api-key` (env: `KVARN_API_KEY`); the listing
subcommands take `--json` for scripting, which emits proto field names.

Cancelling stops a run wherever it is: a job still waiting in the backlog is
cancelled where it sits; one already in flight has its context cancelled and the
command returns without waiting — the run unwinds on its own and tears its VM
down. Either way the session ends `cancelled`, not `failed`.

| Subcommand | Purpose |
| --- | --- |
| `start <project> <prompt>` | Start a job, from a branch or from a pull request; flags are listed above. |
| `list` | Jobs newest first. Filters: `--project`, `--state` (repeatable/comma-separated), `--active`, `--mode`, `--pr-ref`, `--since 24h`, `--limit`, `--all` to follow pagination. Preview environments boot through a session of their own; `--include-previews` lists those too. |
| `show <session-id>` | One job in full, including its priority, attempt count and cost. |
| `result <session-id>` | What the job produced in writing, on stdout. `--json` for the session id and state alongside it. |
| `watch <session-id>` | Stream events until the job finishes. `--from` resumes after an event sequence. |
| `events <session-id>` | Replay recorded history and return. `--after`, `--limit`. |
| `cancel [<session-id>]` | Cancel one job, or every job matching `--project`/`--state`/`--mode`/`--pr-ref`. `--dry-run` reports without stopping anything; an unfiltered sweep requires `--all`. |
| `retry <session-id>` | Resubmit a finished job as a new session. `--prompt` replaces the original text, `--watch` follows the new run. |
| `priority <session-id> <priority>` | Reorder a job still waiting in the backlog. Higher runs sooner. |

A retry leaves the original session as the record of what happened, and starts
where the original started: a job submitted against a pull request is retried
against that same pull request. A job that started from a branch and went on to
open a pull request is refused — resubmitting it would open a second one — so
continue it with `kvarn jobs start --pr-ref` instead.

`result` is how a run in a mode that delivers nowhere is read: a review, a
research answer, or anything with `deliver: none`. For a mode that produced
changes it is the summary that became the commit message. The bare form writes
the text alone to stdout so it pipes; a job that has produced nothing says so on
stderr and exits zero.

## `kvarn chat`

Chats with the agent of an interactive session. `start` and `attach` open a
line-based chat; the other subcommands do one step of the chat each, for a
script. Every subcommand takes `--addr` and `--api-key`. How the agent commits,
merges the base branch and delivers its work is in
[Work in a chat](../how-to/work-in-a-chat.md).

| Subcommand | Purpose |
| --- | --- |
| `start <project> [<prompt>]` | Start an interactive session and open its chat. `--file` reads the first message from a file, `--attach` sends files with it, `--detach` prints the session ID and returns. Without a prompt the command asks for one. `--preview` or `--no-preview` decides whether the chat serves a [preview](../how-to/preview-environments.md#preview-a-chat-while-it-works) of its work; without either, `preview.interactive.enabled` in `kvarn.yml` decides. Also `--branch`, `--pr-ref`, `--mode`, `--idempotency-key`, `--meta`. |
| `attach <session-id>` | Open the chat of a session that exists. `--from` shows only the events after a sequence. A suspended session is resumed when the chat opens; `--no-resume` prevents that. |
| `send <session-id> [<text>]` | Send one message. `--file` reads it from a file, `--attach` sends files with it, `--json` prints the response. |
| `interrupt`, `submit`, `suspend`, `resume`, `end <session-id>` | Act on the session. `end` takes `--reason`. `submit` takes `--pr-text`, which also revises the title and description of the pull request when a person wrote or edited them; in the chat, type `/submit pr-text`. See [Revise the text of a pull request](../how-to/work-in-a-chat.md#revise-the-text-of-a-pull-request). |
| `diff <session-id>` | Print the changes as a pull request shows them: from the merge base of the work and the base branch. `--live` reads the VM's workspace as it is now, `--follow` prints the diff again each time the work changes. Also `--name-only`, `--max-bytes`, `--json`. See [Changes of a session](#changes-of-a-session). |
| `file <session-id> <path>` | Print one file of the session's work. `--live` reads the VM's workspace, `--base` prints the file as it is in the starting commit. Also `--max-bytes`, `--json`. |
| `budget <session-id> <usd>` | Set the total the session may spend. See [Control job costs](../how-to/control-job-costs.md#budget-an-interactive-session). |
| `preview status <session-id>` | Print where the session's [preview](../how-to/preview-environments.md#preview-a-chat-while-it-works) is: its state, URLs and serve steps. A session without a live VM shows `stopped` and is not resumed. `--json` prints the response. |
| `preview restart <session-id>` | Stop the serve steps of the preview, start them again and wait for the ready checks, the same way the agent's `preview` tool does. It exits non-zero when the preview does not start again. A suspended session is refused, not resumed: a resume brings the preview back by itself. `--json` prints the response. |

### Messages in the chat

Type a line and press Enter to send it. A line that starts with `/` is a
command; `/help` lists them. Start a line with `//` to send a message that
starts with `/`. When the agent asks a question with numbered choices, type the
number to answer with that choice.

A message can have more than one line. There are two forms:

- **Continuation** — end a line with `\` and the message continues on the next
  line. The `\` is removed. Use it for a few typed lines.
- **Block** — type `"""` on a line of its own, then the text, then `"""` on a
  line of its own again. The lines between are sent as they are, also a line
  that ends in `\`. Use it to paste text, and to send a message whose last
  character is `\`.

Inside a message, a line that starts with `/` is text, not a command. At a
terminal the prompt changes to `...>` or `""">` while a message is open.
Ctrl-C discards an open message and does not interrupt the turn. If the input
ends while a message is open, the chat sends nothing and says so. The same
forms work when `start` asks for the first message.

A script can pipe the same input into `kvarn chat attach`:

```sh
kvarn chat attach <session-id> <<'EOF'
"""
Here is the failing test output:
/home/kvarn/src/app_test.go:42: want 3, got 4
"""
/quit
EOF
```

### Files in the chat

| Command | Purpose |
| --- | --- |
| `/attach [DELIVERY=]PATH...` | Stage files for the next message. Put a path with spaces in quotes, or write a `\` before each space. |
| `/attachments` | List the staged files with their sizes and types. |
| `/unattach` | Remove all staged files. |
| `/send` | Send the staged files without text. |

The next message sends the staged files with it. If the send fails, the files
stay staged. `/attach` reads and checks the files at once, with the rules of
`kvarn jobs start --attach`, and counts the files staged before: a missing
file, a name given twice, a file over a limit or a file that cannot go into the
prompt is refused, and that `/attach` stages nothing. The prompt shows the
number of staged files. To leave the chat, use `/quit` or Ctrl-D.

A message's files follow the rules and limits of
[`kvarn jobs start --attach`](#kvarn-jobs-start-project-prompt). The delivery
`prompt` or `both` puts a file into that message to the agent, not into the
first message of the session.

### One-shot messages

`kvarn chat send` takes the message in one of three ways: as the argument, from
a file with `--file PATH`, or from stdin with `-` (as the argument or as
`--file -`). The text from a file or stdin is sent as it is, so it can have any
number of lines. Give text or `--file`, not both. `--attach [DELIVERY=]PATH` is
repeatable, and a message can be only files:

```sh
kvarn chat send <session-id> --file notes.md --attach prompt=screenshot.png
git diff | kvarn chat send <session-id> -
kvarn chat send <session-id> --attach vm=dump.sql
```

The command checks the files before it sends. It sends the message with one
idempotency key and tries again with the same key when the orchestrator cannot
be reached, so a retry never records the message twice. `--idempotency-key`
sets the key, which makes a repeat of the whole command safe as well.

`kvarn chat start` takes `--file` too. The chat reads its lines from stdin, so
a first message from stdin (`-` or `--file -`) needs `--detach`.

### Changes of a session

`kvarn chat diff` and `kvarn chat file` read the session's work from one of two
sources:

- **Last checkpoint** (the default) — the commit the orchestrator records at
  the end of each turn and before a suspend. It needs no VM, so a suspended
  session is not resumed for it. Edits of a running turn are not in it yet.
- **Live workspace** (`--live`) — the VM's workspace as it is now, with the
  edits of a running turn. The agent's own `git status` does not change,
  because the orchestrator stages into a private copy of the git index. Files
  that `.gitignore` excludes are not included. When the session has no VM
  (suspended, not started, or closing), or the VM does not answer, the command
  shows the last checkpoint and says why on stderr.

`kvarn chat diff` shows the changes the way the "files changed" view of a
pull request does: from the merge base of the work and the base branch, as
the chat's `origin` serves that branch. When the agent merges new commits of
the base branch into its work, the diff shows only the work's own changes, not
the commits that the merge brought in. When the history holds no merge base
(for example, a shallow clone), the diff starts at the commit the session
started from. `kvarn chat file --base` always shows the file in the commit the
session started from.

`kvarn chat diff --follow` keeps running until the session ends. It prints the
diff of the live workspace first, then a new full diff each time the work
changes: after an agent tool call that can change files, at the end of a turn,
and when the session suspends or resumes. A line on stderr before each diff
names its source and revision. The revision is the hash of the git tree, so
the same content always has the same revision. A diff is printed only when the
revision changed.

```sh
kvarn chat diff <session-id> --live --name-only
kvarn chat diff <session-id> --follow
kvarn chat file <session-id> src/app.go --live
kvarn chat file <session-id> src/app.go --base
```

In the chat, `/diff` shows the diff of the last checkpoint and `/diff live` the
diff of the live workspace. `/diff live` writes a line before the diff that
names its source and revision, and says why when it shows the last checkpoint
instead. Both take a largest size in bytes, such as `/diff live 50000`.

### Results of a submit

`kvarn chat submit` and `/submit` return when the orchestrator accepts the
submit. The submit then asks the agent to commit the changes that are left,
validates the work, checks the agent's commits, writes a summary and hands the
work to the delivery. The delivery pushes the agent's commits as they are; see
[What a submit delivers](../how-to/work-in-a-chat.md#what-a-submit-delivers).
The session waits for input again as soon as the
delivery has the work, which is before the push lands. The session's message
says how the submit ended, such as `Submitted: <url>` or
`Submit stopped: required validation steps failed`. After a submit with
`--pr-text`, the message also says what happened to the pull request text, for
example `At the user's request, kvarn replaced the pull request description
...` or `The pull request title and description were not revised as the user
asked: the session's budget is spent.`

A program that follows a session over the API reads the outcome from the
`SubmitResult` event of `WatchSession` instead of from that message.
`SubmitSession` returns a `submit_id`, and every `SubmitResult` of the submit
carries it. Each submit gets exactly one result with `final` set. Before it, a
delivery that waits to try again sends results with the outcome
`RETRY_SCHEDULED`, which say when the next attempt starts. The outcomes are:

| Outcome | Final | Meaning |
| --- | --- | --- |
| `DELIVERED` | yes | The commits are on the forge. `pull_request_url`, `branch` and `commit` are set; `commit` is the newest commit of the submit. `pull_request_created` says whether this submit opened the pull request or added commits to it. |
| `NOTHING_NEW` | yes | Nothing changed since the last submit. |
| `NOTHING_DELIVERED` | yes | The mode delivers nowhere, or the project has no forge. |
| `RETRY_SCHEDULED` | no | A delivery attempt failed in a way that can pass later. `attempts`, `next_attempt_at` and `retry_deadline` are set. |
| `STOPPED` | yes | The validation or the [commit checks](../how-to/work-in-a-chat.md#why-a-submit-is-refused) stopped the submit, or a turn that the submit started did not end with a reply. Nothing was delivered. |
| `FAILED` | yes | The submit failed before the delivery started. Nothing was delivered. |
| `DELIVERY_FAILED` | yes | The delivery failed for good. Steps that landed stay; the message says what the next submit does about them. |
| `CANCELLED` | yes | The delivery was cancelled. |
| `INTERRUPTED` | yes | The session ended, or the orchestrator stopped, before the delivery had the work. |

A delivery goes on when the session ends and when the orchestrator restarts,
so the final result can come after the session is `completed`. The event is
recorded, so `ListSessionEvents` and a `WatchSession` from an earlier
sequence return it.

## `kvarn modes`

Lists the agent modes a job can run in. It talks to no orchestrator: the
built-in modes are compiled into the CLI, and a repository's own modes live in
its `kvarn.yml`.

| Subcommand | Purpose |
| --- | --- |
| `list` | Every mode, resolved: its source, workspace, validation policy, starting point and delivery. `--dir` selects the repository whose `kvarn.yml` is read (default `.`), `--json` for scripting. |

A mode defined in `kvarn.yml` shows up here exactly as a run will resolve it —
inheritance applied — so this is the way to check what `extends` actually
produced. See [`kvarn.yml`](kvarn-yml.md#modes).

## `kvarn queue`

Reads the backlog as a queue: whether the host is full, and what runs next.

| Subcommand | Purpose |
| --- | --- |
| `status` | Backlog depth and pipeline population against their bounds, waiters awaiting capacity, pool usage, the host disk guard, and a per-project split. |
| `list` | The backlog in dispatch order, with each entry's position, configured priority and the effective priority it is ordered by. `--project`, `--limit`. |
| `drain` | Stop dispatching so the host can be stopped safely. `--reason`, `--wait`, `--timeout` (default `30m`), `--interval` (default `5s`). Needs the `host` capability. |
| `resume` | Start dispatching from the backlog again. Needs the `host` capability. |

Effective priority is the configured priority plus one level per
`priority_age_step` waited, clamped to the highest priority in the backlog. A
filtered `list` keeps positions relative to the whole backlog, so an entry's
place is its place in the queue rather than among the rows shown.

`drain --wait` blocks until nothing is left running and exits non-zero if that
has not happened within `--timeout`, so it can be the first line of a stop
script. See [Take a host out of service](../how-to/take-a-host-out-of-service.md).

Both take `--addr`, `--api-key` and `--json`.

## `kvarn preview`

Brings [preview environments](../how-to/preview-environments.md) up and down: a
long-lived VM pinned to a branch, reachable at a stable hostname.

| Subcommand | Purpose |
| --- | --- |
| `up <project> <ref>` | Register a preview of a branch and boot it. Prints each boot phase to stderr and the URLs to stdout. `--no-wait` returns as soon as the boot starts. `--pr <n>` gives the pull request that a repository whose site hostnames use `{pr}` needs. `--fresh` discards the preview's saved state first, so it comes up empty. |
| `down <project> <ref>` | Stop the VM, saving whatever state the repository declared and keeping the record and hostname so the next request boots it again. `--no-state` skips the save. `--remove` forgets the preview entirely, releases its hostnames and drops its saved state. |
| `ls` | Preview environments with their state, URL, how long since each booted and was last requested, and how much saved state each holds. The preview of a chat shows `chat <session-id>` in place of the ref. `--project`. |
| `logs <project> <ref>` | The retained tail of what the preview's services printed. `logs <project> --session <session-id>` reads the preview of a chat, with the output of its setup steps. |
| `reset <project> <ref>` | Drop a preview's saved state without touching the preview. It has to be stopped first, or the next stop would write over what this deleted. |
| `prune` | Drop saved preview state nothing has come back to, the sweep the orchestrator runs periodically. `--older-than 720h` overrides the configured retention. |

All take `--addr`, `--api-key` and `--json`.

Output is split so `up` pipes: phases and summaries go to stderr, URLs to
stdout, so `open "$(kvarn preview up proj my-branch)"` works.

Previews are only available when the host has a
[`[preview]` section](orchestrator-toml.md#preview); without one every
subcommand reports the feature as unimplemented.

The preview of a chat belongs to the chat: `up`, `down` and `reset` name a
branch, so they cannot reach it. End the chat to stop it. A person who opens
the hostname of a suspended chat in a browser resumes the chat.

## `kvarn local`

Runs the same work the orchestrator does, in a VM on this machine, against the
working directory. There is no clone, no project registration and no forge: the
tree you are sitting in is the source. This is where a `kvarn.yml` gets written
and debugged before anything is pushed.

Every subcommand takes `--dir`, `--no-cache`, `-v`/`--verbose`, `--logs`,
`-p`/`--project`, `--secrets-file` and `--disk-image-path`. Secrets are resolved
from the same store the orchestrator uses; `--project` names which project's
secrets to use, and is inferred from the checkout's `origin` remote when the
project is registered.

### `kvarn local test`

Runs dependencies, setup, health checks and validation **without invoking the
agent** — the fastest way to check a `kvarn.yml`. Prompt validation steps need
an agent, so they are skipped.

### `kvarn local job <prompt>`

Runs the coding agent against the working directory. Write-capable modes require
exactly one of `--diff` or `--apply`.

A local job does not let the agent commit: it has no git endpoint, and it gives
back the changes as a diff from the commit it started from. For this reason it
refuses `--mode resolve-conflicts`, which merges a base branch and commits the
merge. Run that mode as an orchestrator job.

| Flag | Default | Purpose |
| --- | --- | --- |
| `--diff` | — | Write a unified diff of all changes to stdout. |
| `--apply` | — | Copy changed files from the VM back onto the working directory. |
| `--mode` | `auto` | Built-in agent mode. Modes a repository defines are for orchestrator jobs; a local job has no forge to deliver to. |
| `--model` | `coding-agent` | Model the `coding-agent` class resolves to for this job. |
| `--max-validation-retries` | `0` | Additional agent passes after a required validation failure. |
| `--attach` | — | File to give the agent, as `[DELIVERY=]PATH` (repeatable), with the same rules as [`kvarn jobs start --attach`](#kvarn-jobs-start-project-prompt). |
| `--cache-quota` | `5G` | Per-project tool-cache limit for the LRU sweep. |
| `--agents-file`, `--credentials-file` | `~/.config/kvarn/…` | Config overrides. |

### `kvarn local preview`

Brings the repository's [`preview:` block](kvarn-yml.md#preview) up against the
working tree: setup runs, the serve steps start, the ready checks have to pass,
and then each site is forwarded to a loopback port until Ctrl-C. Output from the
servers streams to the terminal once the preview is up.

| Flag | Default | Purpose |
| --- | --- | --- |
| `--port site=N` | the site's own port | Bind a site on a specific host port. Repeatable. Fails if the port is taken. |
| `--base-domain` | — | Serve the sites on hostnames under this domain instead of loopback ports. |
| `--ref` | `local` | Ref label the `{ref}` part of a site's host pattern expands to. |
| `--pr` | `local` | What the `{pr}` part of a site's host pattern expands to, for a repository whose sites are named by pull request. |
| `--ingress-port` | the shared guest port, else `8080` | Host port every site is served on with `--base-domain`. |
| `--fresh` | off | Discard the preview's saved state before booting, so it comes up empty. |
| `--no-state` | off | Do not save the preview's state on the way out. |

A site is served on the port it listens on inside the VM whenever that port is
free on the host, so its own absolute URLs keep working; if it is taken, the
kernel picks another and the printed URL is the one to use. Sites that share a
guest port get a host port each, since locally the port is what tells them apart.
Each site's URL is in the environment as `KVARN_PREVIEW_URL_<SITE>` before the
serve steps run, exactly as it is on the orchestrator — the difference is that
it is a `localhost` URL rather than a hostname in the operator's domain.

With `--base-domain sws.local` the sites get hostnames instead, expanded from the
same `host` patterns by the same resolver the orchestrator uses, and one
Host-routed listener serves all of them. `--port` does not apply then; use
`--ingress-port` to choose the port that listener binds. The names have to
resolve to `127.0.0.1` on this machine, and the command prints the `/etc/hosts`
line to add for any that do not. See
[preview environments](../how-to/preview-environments.md#serve-them-under-real-hostnames).

A repository that declares [`preview.state`](kvarn-yml.md#previewstate) keeps
its state here too: it is unpacked before setup runs and written back out on
Ctrl-C, keyed on the working directory and `--ref`. `--no-cache` governs the
tool cache only — state is separate, and `--fresh` is what ignores it.

## `kvarn key`

Manages `apikeys.toml` directly; no running orchestrator is required, and the
orchestrator picks up changes on the next request.

```sh
kvarn key create --name ci --projects myproj
kvarn key create --name admin --projects '*' --expires 720h
kvarn key create --name ops --projects '*' --capability host
kvarn key list
kvarn key disable <key-id>
kvarn key revoke <key-id>
```

| Command | Flags |
| --- | --- |
| `create` | `--name` (required), `--projects` (default `*`, repeatable or comma-separated), `--capability` (repeatable; `host`), `--expires` (RFC3339 timestamp or Go duration), `--api-keys-file` |
| `list` | `--api-keys-file` |
| `disable <key-id>` | `--api-keys-file` |
| `revoke <key-id>` | `--api-keys-file` |

The full token is printed once at creation and never again.

## `kvarn secrets`

Manages per-project runtime secrets in `secrets.toml`.

```sh
printf '%s' "$API_TOKEN" | kvarn secrets set my-project API_TOKEN
kvarn secrets set my-project GITHUB_TOKEN --type managed --value "$GITHUB_TOKEN"
kvarn secrets list my-project
kvarn secrets remove my-project API_TOKEN
```

| Command | Flags |
| --- | --- |
| `set <project> <name>` | `--type` (`env` or `managed`, default `env`), `--value` (read from stdin when omitted), `--secrets-file` |
| `list <project>` | `--secrets-file`. Values are never printed. |
| `remove <project> <name>` | `--secrets-file` |

## `kvarn repo`

Manages the host-side bare mirrors. `list`, `gc` and `clear` read the on-disk
store directly with no running orchestrator; `pull` reaches the forge and so
resolves credentials the way a job would.

| Command | Flags |
| --- | --- |
| `pull <project>` | `--branch` (default: the project's default branch), `--depth` (`0` keeps everything), `--dir`, `--projects-file`, `--forges-file`, `--credentials-file` |
| `list` | `--dir` |
| `gc [<project>]` | `--older-than` (drop branch refs unused for longer, e.g. `720h`; empty keeps all), `--dir` |
| `clear <project>` | `--dir` |

`--dir` defaults to `~/.cache/kvarn/repos` everywhere.

## `kvarn cache`

Manages the per-project tool caches restored into each VM.

| Command | Flags |
| --- | --- |
| `list` | `-p`/`--project`, `--cache-dir` |
| `clear [<project>]` | `--all`, `--cache-dir` |
| `evict` | `--per-project`, `--global`, `--cache-dir` |

`--cache-dir` defaults to `~/.cache/kvarn`.

## `kvarn image-cache`

Manages the pull-through OCI image cache every image a job pulls goes through.

| Command | Flags |
| --- | --- |
| `list` | `--dir` |
| `stats` | `--dir` — totals plus hit/miss counters. |
| `clear` | `--all`, `--repo` (e.g. `library/python`), `--dir` |
| `evict` | `--global` (required, e.g. `50G`), `--dir` |

`--dir` defaults to `~/.cache/kvarn/image-cache`.

## `kvarn nix-cache`

Manages the pull-through Nix binary cache every closure a job downloads goes
through.

| Command | Flags |
| --- | --- |
| `stats` | `--dir` — totals plus hit/miss counters. |
| `clear` | `--all` (required), `--dir` |
| `evict` | `--global` (required, e.g. `20G`), `--dir` |

`--dir` defaults to `~/.cache/kvarn/nix-cache`.

## `kvarn image`

Resolves and pre-seeds the VM disk image.

| Command | Flags |
| --- | --- |
| `pull` | `--version` (a version or semver range; env `KVARN_IMAGE_VERSION`), `--arch` (`arm64` or `amd64`) |
| `path` | `--version`, `--arch`, `--no-download` (resolve a local or cached image only) |

```sh
kvarn image pull                              # download the current version
KVARN_IMAGE_VERSION=0.1.0 kvarn image pull    # a specific version
kvarn image path --no-download                # print a local path, never download
```

## `kvarn version`

Prints the running build: its version, the git revision stamped into the binary
(suffixed `-dirty` when it was built from a modified tree), the Go toolchain,
the platform, and the range of VM image versions this build boots. Everything is
compiled in, so it answers with no orchestrator running.

| Flag | Purpose |
| --- | --- |
| `-s`/`--short` | Print the bare version string, for scripts. |
| `--json` | Emit the same fields as a JSON object. |

`kvarn --version` is shorthand for `kvarn version --short`.

A build reporting version `dev` was built without a release stamp — the revision
row identifies it.
