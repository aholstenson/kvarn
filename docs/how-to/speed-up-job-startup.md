# Speed up job startup

Between "job accepted" and "the agent starts working" sit a clone, a VM boot, a
dependency install and an image pull. Kvarn caches each of those on the host.
All of them are on by default; this guide is about tuning them, and about
keeping them from eating the disk the scheduler is sized from.

## Repository mirrors

Kvarn keeps one bare mirror per project under `~/.cache/kvarn/repos/<project>/`,
so ten jobs across ten branches cost one fetch of the shared history rather than
ten full clones. Per job it does as little as the situation allows: if it
already knows the SHA it needs and has it, no network at all; otherwise one
`ls-remote` for that branch, and a fetch only if the branch actually moved.

```toml
[repos]
enabled = true
prefetch = true
prefetch_interval = "5m"
mirror_depth = 0
branch_retention = "720h"
global_bytes = "100G"
```

Things worth changing:

- **`global_bytes`** — set it. Mirrors live on the same filesystem the scheduler
  sizes its disk pool from, so an uncapped mirror store quietly shrinks what can
  be admitted. With a cap, least-recently-used projects are evicted first.
- **`prefetch_interval`** — the background warm keeps the first job on a project
  off the critical path. Shorten it for projects that move constantly; lengthen
  it on a host with many projects and slow upstreams.
- **`branch_retention`** — how long an unused branch ref is kept. `"0"` never
  prunes.
- **`mirror_depth`** — bound the history the host caches. `0` is full history.
  Per-project overrides go in `projects.toml`.

Manage the store by hand with:

```sh
kvarn repo list
kvarn repo pull my-project --branch main
kvarn repo gc --older-than 720h
kvarn repo clear my-project
```

A mirror whose git commands fail is discarded and rebuilt once; if that fails
too, the job clones directly with a warning. A broken cache never fails a job.

## Clone depth

Each job clones 100 commits of history by default. Override it per project:

```toml
[projects.my-project]
repo = "owner/repo"
clone_depth = 0     # full history — needed for version inference from tags
mirror_depth = 500
```

`clone_depth` bounds what the job and its VM see; `mirror_depth` bounds what the
host caches. If `clone_depth` exceeds `mirror_depth`, the mirror is deepened
rather than serving truncated history — so raising one usually means thinking
about the other.

## Tool caches

Language package managers and build caches are captured after a run and restored
into the next VM for the same project. [Registered
tools](../reference/registered-tools.md) need no configuration — declaring the
nixpkgs attribute is enough. Unregistered ones are added with a `cache:` block in
`kvarn.yml` — see
[Configure a repository](configure-a-repository.md#cache-what-the-build-downloads).

Quotas, swept LRU:

```toml
[cache]
per_project_bytes = "10G"
global_bytes = "100G"
```

```sh
kvarn cache list
kvarn cache evict --per-project 10G --global 100G
kvarn cache clear my-project
```

## OCI image cache

Container images are pulled through a host-side registry cache rather than from
the upstream registry in every VM. The mirror is written into the guest's
container configuration at boot, so it covers every pull a job makes — anything
a step pulls through `docker`/`podman` or a compose file:

```toml
[image-cache]
enabled = true
upstreams = ["docker.io", "ghcr.io", "quay.io", "gcr.io"]
manifest_tag_ttl = "5m"
global_bytes = "50G"
```

`manifest_tag_ttl` is how long a tag → digest resolution is trusted before
re-checking upstream; digests themselves are immutable and cached indefinitely.
Shorten it if you deploy against fast-moving tags, lengthen it to cut registry
round trips.

```sh
kvarn image-cache stats
kvarn image-cache evict --global 50G
kvarn image-cache clear --repo library/python
```

## Nix binary cache

A dependency install downloads its closure from `cache.nixos.org`. That
download goes through a host-side binary cache instead of leaving the host once
per VM. The cache is listed as a substituter in the guest's Nix configuration
at boot, ahead of the public caches it fronts, so it covers every Nix command a
job runs: the `dependencies` install, and anything the agent runs with `nix
shell` or `nix run` after it. The guest still unpacks each archive into its own
store, so a warm install takes seconds rather than nothing.

The cache is content-addressed. An archive is named by the hash of its bytes
and is verified against that name before it is kept, and a store path's record
never changes upstream, so there is nothing to expire and one cache serves
every project on the host. Signatures pass through untouched; the guest checks
them against the upstream's key as it would without the cache.

```toml
[nix-cache]
enabled = true
upstreams = ["https://cache.nixos.org"]
global_bytes = "20G"
```

Adding an upstream that signs with its own key also needs that key in
`trusted_public_keys`, or the guest refuses what the cache serves from it:

```toml
[nix-cache]
upstreams = ["https://cache.nixos.org", "https://nix-community.cachix.org"]
trusted_public_keys = ["nix-community.cachix.org-1:mB9FSh9qf2dCimDSUo8Zy7bkq5CX+/rkCWyvRCYg3Fs="]
```

If the host cache cannot answer, Nix falls through to the upstream itself, so
a job is never worse off for having it configured.

```sh
kvarn nix-cache stats
kvarn nix-cache evict --global 20G
kvarn nix-cache clear --all
```

## VM disk image

The VM disk image is resolved once and shared. Pre-seed it so the first job
after an upgrade doesn't wait on a download:

```sh
kvarn image pull
kvarn image path --no-download   # what would be used, without fetching
```

On Linux, the resolved image is the **backing file** of every VM's disk, not a
copy: booting writes ~200 KiB instead of duplicating gigabytes, and concurrent
VMs share one copy in the host page cache. That means the resolved path must
stay byte-stable while any VM is using it. Cached images satisfy this; a local
`task image:build`, which rewrites `dist/<arch>/disk.qcow2` in place, does not —
don't rebuild the image while jobs are running against it.

## Where the boot time goes

Each boot that succeeds reports how long each of its phases took. Use it to
find the phase to make faster before you change a setting above. A boot is
the first start of a job or a chat, and also each resume of a suspended chat.

`kvarn jobs watch` and `kvarn chat` show one line when the sandbox is ready:

```
14:02:44 [boot] booted in 41s (backlog 1.2s, clone 1.8s, vm_create 9.1s, runner_connect 2.4s, dependencies 25s)
```

The line names only phases of 0.1 s or more. The total starts when the job
entered the backlog, or when the resume started, and it is a little more than
the sum of the phases, because the short steps between them are not phases.
The same data is in the orchestrator log as one `sandbox ready` line, with a
`<phase>_ms` field for each phase and `total_ms` for the whole boot.

| Phase | What it measures | What makes it faster |
| --- | --- | --- |
| `backlog` | Wait in the backlog until the run started | More capacity; see [Tune host capacity](tune-host-capacity.md) |
| `staging` | Wait for a clone permit | A higher `max_concurrent_clones` |
| `clone` | Clone of the repository on the host | A warm mirror, a smaller `clone_depth` |
| `config` | Read `kvarn.yml`, settle the mode, plan the attachments | — |
| `merge_base` | Fetch of the base branch and the pull request's branch into the clone, for the agent's git | A warm mirror |
| `admission` | Wait in the scheduler for capacity | More capacity, smaller VM requests |
| `vm_create` | The provider's VM create, all attempts added together | A pre-pulled disk image (`kvarn image pull`) |
| `runner_connect` | Wait for the runner in the guest to register | — (guest boot time) |
| `guest_config` | Proxy CA, host aliases and git identity in the guest | — |
| `transfer` | Upload of the repository and checkout in the guest | A smaller `clone_depth` |
| `cache_restore` | Restore of the tool caches | Smaller cache paths |
| `dependencies` | Install of the `kvarn.yml` dependencies | The Nix binary cache, fewer dependencies |
| `tools` | Profile scripts, shell session and tool provisioning | — |
| `setup` | The `kvarn.yml` setup steps and health checks | Faster setup steps |
| `snapshot_restore` | Restore of a chat's VM from a memory snapshot | — |

With `--otel-metrics-enabled`, the histogram `kvarn.sandbox.boot_phase_seconds`
records every phase with the labels `project`, `kind` and `phase`. The phase
`total` is the whole boot. `kind` is `start` for the first boot,
`snapshot_resume` for a chat that resumed from a memory snapshot, and
`cold_resume` for a chat that resumed on a new VM from its checkpoint. A cold
resume also keeps the time of a snapshot that did not resume. Compare one
project's phases across many boots: a large `dependencies` share means a
prepared disk per project would help, and a large `vm_create` plus
`runner_connect` share means VMs that are already booted would help. A boot
that fails is not reported.

## What the log tells you

At info level the orchestrator logs the work it actually did and the time it
spent: a mirror created, a branch fetched with the tips it moved between, a
clone taken from the mirror or the forge, a prefetch pass summarized, space
reclaimed, a lock waited on for more than a second. Each line carries the
project, the branch and a duration, so "why was this job slow to start" is
answerable from the log alone. Set `KVARN_LOG_LEVEL=debug` for the per-step
detail behind it.
