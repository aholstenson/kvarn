# `orchestrator.toml`

Host-level settings for the orchestrator: how much of the machine jobs may use,
how big the caches may grow, and how long history is kept. Unlike the other
config files this one is **read once at startup**; changing it needs a restart.

Default location `~/.config/kvarn/orchestrator.toml`, overridable with
`--orchestrator-file`. A missing file is equivalent to an empty one — every
setting has a built-in default.

```toml
[scheduler]
cpus = 32
memory = "96G"
disk = "400G"

[scheduler.per_project]
max_jobs = 4

[cache]
global_bytes = "150G"

[repos]
prefetch_interval = "10m"

[sessions]
retention = "1440h"
```

## `[scheduler]`

The admission pool. Every job is charged the `vm.cpus`, `vm.memory` and
`vm.disk` from its repository's [`kvarn.yml`](kvarn-yml.md); a job that does not
fit waits in the queue.

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `cpus` | int | host CPU count | Total vCPUs in the pool, before overcommit. |
| `memory` | size | 75% of host memory | Total pool memory. Strict — never overcommitted. |
| `disk` | size | 75% of free space on the image filesystem | Total pool disk, before overcommit. |
| `cpu_overcommit` | float | `1.5` | Multiplier on `cpus`. Must be ≥ 1.0. |
| `disk_overcommit` | float | `3.0` | Multiplier on `disk`. Must be ≥ 1.0. Set to `1.0` to charge each job its full request. |
| `disk_floor` | size | 10% of the pool | Real free space the VM disk filesystem must keep. Admission pauses below it. `"0"` disables the guard. |
| `max_vm_lifetime` | duration | `24h` | Host-wide failsafe on per-VM wall time. |
| `backfill_grace` | duration | `1m` | How long a queued job may be skipped by later jobs that fit before it holds the line. `"0"` is strict FIFO. |
| `priority_age_step` | duration | `5m` | How long a queued job waits to gain one level of effective priority. `"0"` disables aging, letting priority strictly dominate. |
| `max_queue` | int | `64` | Jobs that may occupy the in-memory pipeline at once — cloning, waiting for capacity, or running. Work beyond it waits in the backlog. `0` is unbounded. |
| `max_backlog` | int | `1000` | Jobs the durable backlog will accept. Submissions beyond it are refused. `0` is unbounded. |
| `max_queue_wait` | duration | `24h` | Fail a backlog entry that has waited this long without being dispatched. `"0"` never expires. |
| `max_attempts` | int | `3` | Dispatches one job may have. A run interrupted by a restart returns to the backlog and spends one. `0` disables the cap. |
| `max_concurrent_clones` | int | `4` | Jobs that may clone and read their `kvarn.yml` at once — work that happens *before* admission. `0` is unbounded. |

Disk is overcommitted because a job is charged its VM's *virtual* disk size
while the image on the host stays thin — a qcow2 overlay on Linux, an APFS
copy-on-write clone on macOS. `disk_floor` is what makes that safe: real free space is measured
continuously, and admission stops entirely while it is under the floor.

Sizes accept `M`, `MiB`, `G`, `GiB`. Durations use Go syntax (`30s`, `10m`,
`4h`).

### Flags and environment

Each scheduler field also has a flag and an environment variable, which take
precedence over this file:

| Flag | Environment variable |
| --- | --- |
| `--sched-cpus` | `KVARN_SCHED_CPUS` |
| `--sched-memory` | `KVARN_SCHED_MEMORY` |
| `--sched-disk` | `KVARN_SCHED_DISK` |
| `--sched-cpu-overcommit` | `KVARN_SCHED_CPU_OVERCOMMIT` |
| `--sched-disk-overcommit` | `KVARN_SCHED_DISK_OVERCOMMIT` |
| `--sched-disk-floor` | `KVARN_SCHED_DISK_FLOOR` |
| `--sched-backfill-grace` | `KVARN_SCHED_BACKFILL_GRACE` |
| `--sched-priority-age` | `KVARN_SCHED_PRIORITY_AGE_STEP` |
| `--sched-max-queue` | `KVARN_SCHED_MAX_QUEUE` |
| `--sched-max-backlog` | `KVARN_SCHED_MAX_BACKLOG` |
| `--sched-max-queue-wait` | `KVARN_SCHED_MAX_QUEUE_WAIT` |
| `--sched-max-attempts` | `KVARN_SCHED_MAX_ATTEMPTS` |
| `--sched-max-clones` | `KVARN_SCHED_MAX_CLONES` |
| `--sched-max-vm-lifetime` | `KVARN_SCHED_MAX_VM_LIFETIME` |

For the numeric flags, `0` (or empty) means "not set — fall through to the file,
then the default". To express *unbounded* on the command line for
`--sched-max-queue`, `--sched-max-backlog`, `--sched-max-attempts` and
`--sched-max-clones`, pass `-1`; in this file the same thing is written as `0`.

## Per-tenant caps

`[scheduler.per_project]` and `[scheduler.per_key]` cap what any one project or
API key may hold at once, summed across its running jobs.

```toml
[scheduler.per_project]
max_jobs = 4
max_cpu = 16
max_memory = "48G"
max_disk = "200G"

[scheduler.per_key]
max_jobs = 2
```

| Key | Type |
| --- | --- |
| `max_jobs` | int |
| `max_cpu` | int (whole vCPUs) |
| `max_memory` | size |
| `max_disk` | size |

Every field is optional, and an unset field does not cap that dimension at all —
the right default for a single-tenant host. These are the values a project
([`projects.toml`](projects-toml.md#concurrency-caps)) or key
([`apikeys.toml`](apikeys-toml.md)) inherits when it sets none of its own; an
explicit `0` there means unlimited even when a default exists here.

A job over its tenant's cap waits without blocking other tenants.

## `[cache]`

Disk quotas for the per-project tool caches restored into each VM.

| Key | Type | Default |
| --- | --- | --- |
| `per_project_bytes` | size | `10G` |
| `global_bytes` | size | `100G` |

Least-recently-used layers are evicted to stay under both. Inspect the store
with `kvarn cache list`.

## `[image-cache]`

The pull-through OCI registry cache. It is reachable on the per-VM gateway and
registered as a mirror in the guest's container configuration at boot, so every
image a job pulls goes through it.

| Key | Type | Default |
| --- | --- | --- |
| `enabled` | bool | `true` |
| `listen_addr` | `host:port` | `10.0.2.1:5000` |
| `upstreams` | list of strings | `["docker.io", "ghcr.io", "quay.io", "gcr.io"]` |
| `manifest_tag_ttl` | duration | `5m` |
| `global_bytes` | size | `50G` |

`manifest_tag_ttl` is how long a tag → digest resolution is trusted before it is
re-checked upstream; digests themselves are immutable and cached indefinitely.
Inspect the store with `kvarn image-cache stats`.

## `[nix-cache]`

The pull-through Nix binary cache. It is reachable on the per-VM gateway and
listed as a substituter in the guest's Nix configuration at boot, ahead of the
upstreams it fronts, so every closure a job downloads goes through it.

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `enabled` | bool | `true` | |
| `listen_addr` | `host:port` | `10.0.2.1:5001` | |
| `upstreams` | list of URLs | `["https://cache.nixos.org"]` | Each is addressed by its hostname, e.g. `http://10.0.2.1:5001/cache.nixos.org` inside the guest. |
| `trusted_public_keys` | list of strings | unset | Signing keys added to the guest's trust list. The image already trusts `cache.nixos.org`. |
| `global_bytes` | size | `20G` | LRU cap on the archives kept. Store path records are small and not swept. |

The cache is content-addressed, so nothing in it expires. Inspect the store
with `kvarn nix-cache stats`.

## `[repos]`

Host-side bare mirrors, one per project, so concurrent jobs on one repository
share a single fetch.

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `enabled` | bool | `true` | `false` makes jobs clone directly from the forge. |
| `dir` | path | `~/.cache/kvarn/repos` | Mirror root. |
| `prefetch` | bool | `true` | Warm mirrors in the background so the first job on a project does not pay for the initial clone. |
| `prefetch_interval` | duration | `5m` | How often the background warm runs. Must be positive. |
| `mirror_depth` | int | `0` | History mirrors keep. `0` is full history. Overridable per project. |
| `branch_retention` | duration | `720h` | How long an unused branch ref is kept. `"0"` never prunes. |
| `global_bytes` | size | unset | LRU cap across all mirrors, evicting by project last-used. Empty means no cap. |

Mirrors share the filesystem the scheduler sizes its disk pool from, so an
uncapped mirror store quietly shrinks what can be admitted — `global_bytes` is
what bounds that. Manage the store with `kvarn repo`.

## `[sessions]`

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `retention` | duration | `720h` | How long terminal sessions are kept. `"0"` keeps them forever. |

Pruning runs at startup and hourly; events cascade with their session. The
database path itself is set with `--sessions-db` (default
`~/.config/kvarn/sessions.db`), not in this file.

## `[preview]`

Preview environments: a long-lived VM pinned to a branch, reachable over HTTP
at a stable hostname, booted on demand and stopped when it goes idle. See
[Preview environments](../how-to/preview-environments.md) for setup, and read
the security section there before exposing one.

The section is opt-in. Without it no ingress listener is bound, the previews
database is never opened, and the preview RPCs report the feature as
unimplemented.

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `domain` | hostname | unset | Base domain preview hostnames are formed under. Required to enable previews. |
| `listen` | `host:port` | unset | Address the plain-HTTP ingress listener binds. Required to enable previews. |
| `idle_timeout` | duration | `30m` | Stop a preview that has served no request for this long. A request still open — a WebSocket, an SSE stream — counts as being served throughout. `"0"` never reaps on idle. |
| `unattended_timeout` | duration | `idle_timeout` | Stop a preview this long after the last request that said somebody was looking at it, whatever other traffic has arrived since. `"0"` lets any traffic hold a preview open. Forced to `"0"` when `idle_timeout` is. |
| `max_lifetime` | duration | `8h` | Stop a preview this long after it booted, whatever its traffic. `"0"` disables the cap. |
| `max_concurrent` | int | `3` | How many previews may run at once. `0` is unbounded. |
| `max_memory` | size | unset | Ceiling on one preview VM's memory, below what its `kvarn.yml` asks for. |
| `max_disk` | size | unset | Ceiling on one preview VM's disk. |
| `state_timeout` | duration | `2m` | How long one preview's [state capture](../how-to/preview-environments.md#keeping-state-between-boots) may take. Must be greater than zero. |
| `state_retention` | duration | `720h` | Drop state archives nothing has come back to for this long. Restoring a preview counts as coming back. `"0"` never prunes. |
| `max_state_size` | size | unset | Ceiling on one preview's state archive, over what its `kvarn.yml` asks for. |

`domain` and `listen` are required together: a preview with no name is
unaddressable and one with no listener is unreachable, so setting one without
the other is refused at startup rather than silently half-enabling the feature.

**TLS terminates outside kvarn.** `listen` is plain HTTP with no
authentication, so bind it to an address only your fronting layer can reach — a
tailnet IP, or loopback behind Caddy — and let that layer handle certificates
and access control. There is no ACME client in kvarn.

**Two clocks stop an idle preview, and they measure different things.**
`idle_timeout` runs on all traffic; `unattended_timeout` runs only on the
requests that say a person is there — a page navigation, or something they
submitted. A page left open in a background tab keeps polling on its own, which
holds `idle_timeout` off indefinitely, so `unattended_timeout` is what bounds
it. Whichever expires first stops the preview.

Raise `unattended_timeout` above `idle_timeout` for an application whose
ordinary use produces no navigations — a single-page app somebody reads without
submitting anything, whose every request after the first page load is an XHR
that cannot be told from a poll. Set it to `"0"` to go back to any traffic being
enough.

Reaching `max_concurrent` does not refuse the next preview outright: the preview
nobody has looked at for longest is stopped to make room, and only a host where
everything running is in active use answers with a holding page. The same
happens when the scheduler's capacity pool has no room for another VM. That
ordering uses the same attention signal, so a forgotten tab's polling does not
buy its preview a place at the expense of one somebody is reading.

Stopping a preview — by idle timeout, lifetime cap or eviction — leaves its
record and hostnames in place, so the next request boots it again. The database
path is set with `--previews-db` (default `~/.config/kvarn/previews.db`), not in
this file.

A repository that declares `preview.state` also has its state written out on
every graceful stop, into `<cache dir>/kvarn/preview-state/`. That directory is
a sibling of the tool caches, not part of them: it is swept by age alone, never
by the cache quota, because nothing in it can be rebuilt by re-running a job.
`state_timeout` is what a drain or a shutdown waits per preview, so it bounds
how long taking the host down can take; `kvarn preview prune` runs the age sweep
by hand.

```toml
[preview]
domain = "preview.example.com"
listen = "100.64.0.1:8080"
idle_timeout = "30m"
unattended_timeout = "30m"
max_lifetime = "8h"
max_concurrent = 3
max_memory = "8G"
state_timeout = "2m"
state_retention = "720h"
max_state_size = "5G"
```

## `[guest_git]`

What the host accepts from the git work of an agent. In a chat, and in a job
whose mode delivers changes, the agent commits in its VM and fetches through a
read-only git endpoint that the host serves. The host takes the agent's commits
out of the VM: in a chat at the end of each turn, in a job after validation.
Before a delivery the host checks the new commits, and only the host pushes.
This section sets how strict that check is. See
[Work in a chat](../how-to/work-in-a-chat.md) and
[What the job pushes](../how-to/follow-up-on-a-pull-request.md#what-the-job-pushes)
for what the agent and the user see.

The `allow_*` keys are trust options. Each is off by default, because each one
lets the agent do something that kvarn cannot verify for you. Turn one on here
for every project on the host, or per project in
[`[projects.<name>.guest_git]`](projects-toml.md#projectsnameguest_git). The
project value wins when both are set, so a project can also refuse what the
host allows.

```toml
[guest_git]
allow_submodule_changes = false
allow_other_identities = false
allow_all_branches = false
max_export_size = "1GiB"
```

| Key | Type | Default | Notes |
| --- | --- | --- | --- |
| `allow_submodule_changes` | bool | `false` | Accept commits that add, remove or move a submodule (a gitlink). |
| `allow_other_identities` | bool | `false` | Accept commits whose author or committer is not the project's commit author. |
| `allow_all_branches` | bool | `false` | Let the VM fetch every branch of the repository. |
| `max_export_size` | size | `1GiB` | The largest bundle of commits that the host takes out of one VM. A larger export fails. Not overridable per project. A value that is not a positive size is refused at startup. |

**`allow_submodule_changes`.** A gitlink records only a commit ID, and that
commit can be in any repository. kvarn cannot fetch or inspect it, so it cannot
show what the change brings in. When the option is off, a commit that changes a
gitlink is refused. A merge that only brings in a submodule change that is
already on the branch it merges is not refused.

**`allow_other_identities`.** Every commit from a VM must have the commit
author that kvarn uses for the project (`commit_author_name` and
`commit_author_email`, see [`forges.toml`](forges-toml.md)) as author and
committer. Another name or email hides who made the commit, so it is refused
when the option is off. The commits that a merge brings in from a branch that
the git endpoint serves are not checked, because other people made them.

**`allow_all_branches`.** When the option is off, the git endpoint serves only
the branch that the chat merges from, the head branch of its pull request, and
the project's default branch. Every other branch is hidden. Each branch that
the VM can fetch is more code and history that the agent can read, so turn this
on only when the agent must work with other branches.

**Git LFS is not supported.** A commit that adds or changes a Git LFS pointer
file is always refused, and no option changes this. The LFS objects would stay
in the VM and never reach the LFS server, so the pushed pointer would point to
nothing.
