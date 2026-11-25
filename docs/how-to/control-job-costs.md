# Control job costs

Every job has a hard USD budget. The agent is warned as it approaches the cap
and the run is cancelled when it reaches it, so a task the agent cannot finish
costs a bounded amount rather than an open-ended one.

The defaults are already conservative: **$5.00 per job**, a warning at **80%**
of that, and **3** validation retries. Nothing is unlimited by default.

## Raise or lower the budget for a project

In [`projects.toml`](../reference/projects-toml.md):

```toml
[projects.my-project]
repo = "owner/repo"
max_cost_usd = 15.0
```

## Set a different budget per mode

Read-only modes are cheap and rarely need the full budget; an `implement` run on
a large codebase may need more:

```toml
[projects.my-project]
repo = "owner/repo"
max_cost_usd = 15.0

[projects.my-project.jobs.review]
max_cost_usd = 1.0

[projects.my-project.jobs.research]
max_cost_usd = 2.0
```

The mode is any name a job can run in: one of the seven built-ins (`auto`,
`implement`, `fix`, `feedback`, `resolve-conflicts`, `review`, `research`) or a mode the
repository defines in its [`kvarn.yml`](../reference/kvarn-yml.md#modes). A
mode of its own is how a workflow gets a cap of its own — a nightly
dependency bump kept to a dollar, say, without touching what `implement`
may spend.

## Set a house default for every project

In [`agents.toml`](../reference/agents-toml.md), so new projects inherit it
instead of silently taking the built-in $5:

```toml
[defaults]
max_cost_usd = 10.0
warn_threshold = 0.75

[defaults.jobs.review]
max_cost_usd = 1.0
```

`warn_threshold` is the fraction of the budget at which the agent receives its
soft warning. It is user-level only — there is no per-project knob.

The five-layer cascade (project mode → project → defaults mode → defaults →
built-in) is documented in
[`agents.toml`](../reference/agents-toml.md#resolution-order). Each field
resolves independently, so overriding one on a project leaves the rest inherited.

## Control validation retries

When a required validation step fails, Kvarn can hand the failure back to the
agent for another pass. Each pass costs money, and the budget is what actually
bounds the total, but retries are worth tuning per mode:

```toml
[projects.my-project]
max_validation_retries = 2

[projects.my-project.jobs.research]
max_validation_retries = 0
```

`0` disables retries. The built-in default is `3`.

A [prompt step](../reference/kvarn-yml.md#prompt-steps) is an agent run on every
attempt, so it adds to what each retry costs. Its spend counts against the same
budget. To make it cheaper, move the `validator` agent to a cheaper class in
[`agents.toml`](../reference/agents-toml.md#per-agent-overrides).

For local jobs, `kvarn local job --max-validation-retries N` does the same; it
defaults to `0` there, since you are watching.

## Budget an interactive session

A chat started with `kvarn chat start` has a budget of its own. The per-job caps
above do not apply to it. It has two caps and a ceiling:

- **Session total** (`max_cost_usd`, built-in **$20**): the most all turns
  together may spend. The total counts across suspends and orchestrator
  restarts.
- **Turn cap** (`max_turn_cost_usd`, built-in **$5**): the most one turn may
  spend. It stops one runaway turn before it takes the whole total.
- **Ceiling** (`max_cost_ceiling_usd`, built-in 4 × the session total): the
  highest value the session total may be raised to.

Set a house default in [`agents.toml`](../reference/agents-toml.md#interactive-sessions)
and override it per project in
[`projects.toml`](../reference/projects-toml.md#interactive-sessions):

```toml
# agents.toml
[defaults.interactive]
max_cost_usd = 30.0
max_turn_cost_usd = 5.0

# projects.toml
[projects.my-project.interactive]
max_cost_usd = 50.0
max_cost_ceiling_usd = 150.0
```

When a turn reaches the turn cap, the turn stops with the outcome
`budget_reached` and the session waits. The next message starts a new turn with
a fresh turn budget.

When the session reaches its total, the running turn stops and the session does
not start a new turn. The chat shows how far you can raise it:

```
[budget] reached: $20.00 of $20.00 spent; raise it with /budget or 'kvarn chat budget', up to $80.00
```

Raise it in the chat with `/budget 40`, or from a script:

```sh
kvarn chat budget <session-id> 40
```

The new total applies to that session only and stays after a suspend or a
restart. The orchestrator refuses a value above the ceiling, or a value that is
not above what the session has spent. A lower value that is still above the
spend is accepted, so the same call can also lower the budget.

You can also submit the work that exists without a raise. Such a submit makes
no model calls: the required validation commands run, and a failure stops the
submit, but the agent does not get a turn to fix it, prompt checks are skipped,
and the pull request gets a default title with a note that no summary was
written.

To give chats a cheaper or faster model, see the `interactive` agent in
[`agents.toml`](../reference/agents-toml.md#per-agent-overrides).

## Choose what the pull-request comment carries

```toml
[projects.my-project.pull_request]
report_cost_on_pr = true
report_worklog_on_pr = true
quote_task = "auto"
```

The first two are on by default and control one section each of the comment
Kvarn posts on the PR: `report_cost_on_pr` the cost summary,
`report_worklog_on_pr` the collapsible work log of what the agent did.

Turn the cost section off for repositories where the figure would be visible to
people who shouldn't see it. Turn the work log off where it is noise — a busy
run's log is long, and on a repository whose reviewers only want the result it
buries it. Neither switch changes what is recorded: the work log is also
emitted as session events, so `kvarn jobs events <session-id>` still shows it.

`quote_task` does the same job for the task or feedback the comment quotes back.
It defaults to `auto`, which shows a short request and folds a long one into a
collapsed block; `collapsed` always folds, `full` never does, and `off` leaves
it out. See
[`forges.toml`](../reference/forges-toml.md#comment-layout) for the full
behaviour.

All three resolve with the content they gate — `[projects.<name>.pull_request]`
→ `[forges.<name>.pull_request]` → `[defaults.pull_request]` in
[`forges.toml`](../reference/forges-toml.md#pull-request-content) → built-in —
so set them once in `forges.toml` to change the habit everywhere and override
per project.

## What a cap trip looks like

A run cancelled by its budget ends as **`failed`**, not `cancelled` — the
distinction is deliberate. `cancelled` means a human asked for it via
`kvarn jobs cancel`; a tripped budget means the job did not achieve what it was asked
to. Both write a final cost snapshot to the session before it goes terminal.

## Choosing a model

Cost per job is also a function of which models run. Every agent picks one of
three classes, and the classes are configured in
[`agents.toml`](../reference/agents-toml.md):

```toml
[models.coding-agent]
model = "anthropic/claude-sonnet-4-6"
reasoning_effort = "medium"
max_output_tokens = 16384
```

`coding-agent` is the balanced class the main loop runs on, and dominates the
bill. `coding-agent-fast` serves the exploration sub-agent, which runs often and
searches rather than reasons: pointing it at a smaller, faster model is usually
the lowest-risk cost reduction available. `coding-agent-reasoning` is the
opposite trade — spent rarely, on planning — so raising it costs less than it
looks like it should.
