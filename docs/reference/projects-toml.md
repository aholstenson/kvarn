# `projects.toml`

Defines the projects the orchestrator will accept jobs for. A job names a
project; everything else — which repository, which forge, what it may spend, how
much of the host it may hold — is resolved from this file.

Default location `~/.config/kvarn/projects.toml`, overridable with
`--projects-file`. Re-read on every request, so edits apply without a restart.

```toml
[projects.my-project]
repo = "owner/repo"
default_branch = "main"
forge = "github"
```

## Identity

| Key | Type | Notes |
| --- | --- | --- |
| `repo` | string | Repository shorthand (`owner/repo`) or a full clone URL. Required. |
| `default_branch` | string | Branch jobs start from when the request does not name one. |
| `forge` | string | Name of an entry in [`forges.toml`](forges-toml.md). Without one, the job runs but cannot push or open a pull request. |

The table key (`my-project` above) is the project name clients pass to
`kvarn jobs start` and the name API-key scopes match against.

## Cost and retries

```toml
[projects.my-project]
repo = "owner/repo"
max_cost_usd = 5.0
max_validation_retries = 3

[projects.my-project.jobs.review]
max_cost_usd = 1.0
```

| Key | Type | Notes |
| --- | --- | --- |
| `max_cost_usd` | float | Hard budget for a job. The agent is warned as it approaches, and the run is cancelled when it is reached. |
| `max_validation_retries` | int | Additional agent passes allowed after a required validation step fails. `0` disables retries. |

`[projects.<name>.jobs.<mode>]` overrides `max_cost_usd`,
`max_validation_retries` and `priority` for one agent mode (`auto`,
`implement`, `fix`, `feedback`, `resolve-conflicts`, `review`, `research`).

Omitting these keys does **not** mean unlimited — the built-in fallbacks are
`max_cost_usd = 5.00` and `max_validation_retries = 3`.
The full cascade, including the user-level defaults in `agents.toml`, is in
[`agents.toml`](agents-toml.md#resolution-order).

### Interactive sessions

`[projects.<name>.interactive]` sets the budget of an interactive session (a
chat) in this project. It takes the same keys as `[defaults.interactive]` in
[`agents.toml`](agents-toml.md#interactive-sessions) and overrides that block
key by key:

```toml
[projects.my-project.interactive]
max_cost_usd = 50.0
max_turn_cost_usd = 10.0
```

| Key | Type | Notes |
| --- | --- | --- |
| `max_cost_usd` | float | Session total over all turns. |
| `max_turn_cost_usd` | float | The most one turn may spend. |
| `max_cost_ceiling_usd` | float | The highest value a client may raise the session total to. |
| `max_validation_retries` | int | Additional agent passes when a submit fails a required validation step. |

A chat never takes `max_cost_usd` or a `jobs.<mode>` block of the project: those
are for one job run. The same rules as in `agents.toml` apply to the values, and
a block that breaks them makes the project fail to load with an error that names
`[projects.<name>.interactive]`.

`report_cost_on_pr` and `report_worklog_on_pr` used to sit here too. They now
live in the `pull_request` table below, with the content they gate. The old
top-level spelling is still read, and kvarn logs a warning naming the file when
it takes a value from it.

## Pull-request behavior

```toml
[projects.my-project]
repo = "owner/repo"
forge = "github"
branch_prefix = "agent"
labels = ["automated", "needs-review"]
commit_author_name = "Project Bot"
commit_author_email = "bot@example.com"
```

| Key | Type |
| --- | --- |
| `branch_prefix` | string |
| `labels` | list of strings |
| `commit_author_name` | string |
| `commit_author_email` | string |

These live on the project rather than the forge because one forge serves many
repositories and label sets and branch conventions vary between them. They are
the highest-precedence layer; see
[`forges.toml`](forges-toml.md#resolution-order). `labels` replaces the
inherited list rather than extending it.

## Pull request content

`[projects.<name>.pull_request]` sets what this project's pull requests, commits
and comments say. It is the most specific operator layer, above the forge and
the global defaults.

```toml
[projects.my-project.pull_request]
body_instructions = "This repo ships a CLI; note any user-visible flag change."
body_footer = "🤖 kvarn · session {{ .SessionID }}"
commit_trailers = ["Kvarn-Session: {{ .SessionID }}"]
report_worklog_on_pr = true
report_cost_on_pr = false
quote_task = "collapsed"

[projects.my-project.pull_request.comment_headers]
new_pull_request = "{{ with .Metadata.issue_id }}**Issue:** {{ . }}{{ end }}"
```

The keys, the three [comment headers](forges-toml.md#comment-headers) and the
template fields available to them, and the rule that `*_instructions`
concatenate across layers rather than overriding are documented once in
[`forges.toml`](forges-toml.md#pull-request-content).

Section structure — the headings a body must carry — is declared by the
repository in [`kvarn.yml`](kvarn-yml.md#pull_request). So are the wording
conventions a repository wants on top of the ones set here.

## Cloning

| Key | Type | Notes |
| --- | --- | --- |
| `clone_depth` | int | History each job clones. Default `100`; `0` clones full history — needed by tooling that infers versions from tags. |
| `mirror_depth` | int | History the host-side mirror keeps for this project. Overrides `[repos].mirror_depth`; `0` is full history. |

The two are separate knobs: `clone_depth` bounds what a job and its VM see,
`mirror_depth` bounds what the host caches on their behalf. A mirror shallower
than `clone_depth` cannot serve it, so it is deepened to match.

## Concurrency caps

```toml
[projects.my-project]
repo = "owner/repo"
max_jobs = 4
max_cpu = 16
max_memory = "48G"
max_disk = "200G"
priority = 10
```

| Key | Type | Notes |
| --- | --- | --- |
| `max_jobs` | int | Concurrent jobs this project may hold. |
| `max_cpu` | int | Total vCPUs across its running jobs. |
| `max_memory` | size | Total memory, e.g. `"48G"`. |
| `max_disk` | size | Total VM disk, e.g. `"200G"`. |
| `priority` | int | Queue ranking against other projects, higher first. Default `0`. |

Each cap falls back to the `[scheduler.per_project]` default in
[`orchestrator.toml`](orchestrator-toml.md#per-tenant-caps) when unset; an
explicit `0` means unlimited even when a host-wide default exists. A job over
its project's cap waits without blocking other projects.

`priority` orders the queue and never reserves capacity. A waiting job gains
effective priority the longer it waits, so a high-priority project cannot starve
a low-priority one. Override it per mode with
`[projects.<name>.jobs.<mode>].priority`.

## `[projects.<name>.preview]`

Whether this project may have [preview
environments](../how-to/preview-environments.md), and under which domain. It is
the middle of three layers: the operator's [`[preview]`
section](orchestrator-toml.md#preview) decides whether the feature exists at
all, this decides whether the project may use it, and the repository's
`kvarn.yml` decides what a preview looks like.

```toml
[projects.my-project.preview]
enabled = true
domain = "preview.my-project.example.com"
allow_forks = false
auto_start = ["pr-{pr}.{domain}"]
```

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `enabled` | bool | inherit | `false` refuses previews for this project even on a host that has them. Unset means previews are available whenever the host has them configured. |
| `domain` | hostname | inherit | Base domain for this project's preview hostnames, instead of the operator's. Useful for giving one repository its own zone. |
| `allow_forks` | bool | `false` | Permit previews of pull requests whose head branch lives in a fork. |
| `auto_start` | list of hostname patterns | none | Hostnames that start a preview by being asked for. See below. |

### `auto_start`

Each pattern must use `{pr}` exactly once and end in `.{domain}`. A request for
a hostname it matches reads the pull request number out of the name, asks the
forge which branch that pull request is, and starts a preview of it — so
`pr-12.preview.my-project.example.com` works without anybody having run `kvarn
preview up`. See [Start previews on
demand](../how-to/preview-environments.md#start-previews-on-demand) for what the
repository has to declare for the name to route.

`{pr}` needs a literal prefix in its own label: `pr-{pr}.{domain}` is fine,
`{pr}.{domain}` is refused, because a pattern that is a whole label on its own
would claim every name in the zone.

The mapping lives here rather than in `kvarn.yml` because it has to be known
before the repository is cloned — when the first request for an unclaimed
hostname arrives there is no checkout to read.

Only open pull requests start anything. A preview started this way is removed,
with its hostname, once its pull request is closed or merged; one an operator
started by hand is never removed on its own.

### `allow_forks`

It defaults to off because a preview runs the branch's own code with the
project's resolved secrets behind its egress proxy, and a fork's branch is
written by somebody without push access to this repository. Turning it on is
reasonable only where the network already restricts who can reach a preview at
all.

## `[projects.<name>.guest_git]`

The trust options for the git work of a chat or a job in this project: what
the host accepts from the commits that the agent makes in its VM. Each key overrides the
same key of the operator's [`[guest_git]`
section](orchestrator-toml.md#guest_git), which in turn defaults to `false`.
Set a key to `true` to allow it for this project only, or to `false` to refuse
it here when the host allows it.

```toml
[projects.my-project.guest_git]
allow_submodule_changes = true
allow_other_identities = false
allow_all_branches = false
```

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `allow_submodule_changes` | bool | inherit, then `false` | Accept commits that add, remove or move a submodule (a gitlink). |
| `allow_other_identities` | bool | inherit, then `false` | Accept commits whose author or committer is not this project's `commit_author_name` and `commit_author_email`. |
| `allow_all_branches` | bool | inherit, then `false` | Let the VM fetch every branch of the repository, not only the branches the chat works with. |

Each option is off by default for one reason:

- A gitlink can point to any commit, in any repository, and kvarn cannot check
  what that commit contains.
- Another author or committer identity hides who made a commit.
- Each branch the VM can fetch is more code and history that the agent can
  read.

Git LFS is not supported: a commit that adds or changes a Git LFS pointer file
is always refused, and no option changes this. The size limit on what the host
takes out of a VM, `max_export_size`, is set for the host only.
