# `agents.toml`

Model classes for the coding agent, the per-agent overrides layered on them,
and the user-level defaults that projects inherit for cost and retry limits.

Default location `~/.config/kvarn/agents.toml`, overridable with
`--agents-file`. Re-read on every request: a job resolves its models as it
starts, so an edit reaches the next job without restarting the orchestrator. A
job already running keeps the settings it started with.

The orchestrator also resolves this file once at startup and refuses to boot if
it cannot — an unknown class name or a model whose provider has no credential is
worth hearing about immediately rather than one failed job later. Once it is
running the stance flips: a file that stops parsing, or that names something
unresolvable, is logged and the last configuration that loaded stays in use, so
a half-saved edit does not take the queue down with it.

## Model classes

Agents do not name models; they name a **class**, a capability tier configured
once and shared by everything that asks for it. Three classes exist:

| Class | Used for | Built-in default |
| --- | --- | --- |
| `coding-agent` | The main agent loop and the `general-purpose` sub-agent — the balanced default. | `anthropic/claude-sonnet-4-6`, effort `medium`, 16384 output tokens, 100 steps. |
| `coding-agent-fast` | High-volume, shallow work where breadth of search beats depth of reasoning (the `explore` sub-agent), and well-specified changes the main agent has already worked out (the `worker` sub-agent). | `anthropic/claude-haiku-4-5`, effort `none`, 8192 output tokens, 100 steps. |
| `coding-agent-reasoning` | Work worth thinking hard about and run rarely enough to pay for it (the `plan` sub-agent). | `anthropic/claude-sonnet-4-6`, effort `high`, 16384 output tokens, 50 steps. |

```toml
[models.coding-agent]
model = "anthropic/claude-sonnet-4-6"
reasoning_effort = "medium"
max_output_tokens = 16384

[models.coding-agent-fast]
model = "anthropic/claude-haiku-4-5"
max_output_tokens = 8192

[models.coding-agent-reasoning]
model = "anthropic/claude-opus-4-6"
reasoning_effort = "high"
```

| Key | Type | Notes |
| --- | --- | --- |
| `model` | string | Provider-qualified model ID, e.g. `anthropic/claude-sonnet-4-6`. |
| `reasoning_effort` | string | One of `none`, `low`, `medium`, `high`. |
| `max_output_tokens` | int | Cap on output tokens per request. |
| `max_steps` | int | Cap on tool-call steps per agent run. |
| `max_attempts` | int | How many times one model call may be tried before it fails, the first try included. Defaults to 10. Set it to `1` to fail on the first error. |

Each key you set replaces the built-in value for that class; keys you leave out
keep theirs. A `[models.<alias>]` block naming something other than the three
classes above is an error, so a typo is reported rather than ignored.

A retried call waits between attempts, longer each time, and honours a
`Retry-After` the provider sends. Every attempt after the first is reported to
anyone watching the job, so a run that is waiting out an overloaded provider
says so rather than looking stalled.

`--model` on `kvarn local job` and `kvarn orchestrator` selects which model the
`coding-agent` class resolves to for that invocation.

## Per-agent overrides

A sub-agent runs on the class it declares — `explore` on `coding-agent-fast`,
`plan` on `coding-agent-reasoning`, `general-purpose` on `coding-agent`, `worker` on `coding-agent-fast`. An `[agents.<name>]` block changes that for
one agent without disturbing the class or any other agent using it:

```toml
# Investigate with the balanced model instead of the fast one.
[agents.explore]
class = "coding-agent"

# Plan on a specific model, and give it more room than the class allows.
[agents.plan]
model = "openai/gpt-5"
reasoning_effort = "high"
max_steps = 80
```

`class` picks the tier; the model keys from the table above are then applied on
top of whichever class was selected. Setting `model` bypasses the class's model
without bypassing the rest of its settings. Agent names are `explore`, `plan`,
`general-purpose`, `worker`, `validator` and `interactive`; any other name is
an error.

`worker` changes files, so a read-only mode does not offer it. It shares
`coding-agent-fast` with `explore`; give it an `[agents.worker]` block to move
it without moving `explore`:

```toml
# Make delegated changes with more room than the fast class allows.
[agents.worker]
max_output_tokens = 16384
reasoning_effort = "low"
```

`validator` is the agent that checks
[prompt validation steps](kvarn-yml.md#prompt-steps). It runs on
`coding-agent-reasoning` by default. The coding agent cannot start it; only a
prompt step does.

```toml
# Check prompt steps with a cheaper model.
[agents.validator]
class = "coding-agent"
max_steps = 40
```

`interactive` is the main agent of an
[interactive session](#interactive-sessions) (a chat started with
`kvarn chat start`). A person waits for each reply, so you can give the chat a
faster or a stronger model than unattended jobs use. Without an
`[agents.interactive]` block the chat runs on `coding-agent`, exactly like the
main loop of a job, and `--model` moves it too. With a block, `--model` does
not apply to it.

```toml
# Reply faster in chats.
[agents.interactive]
class = "coding-agent-fast"
```

Provider API keys are never read from this file. They live in the `[llm]`
block of [`credentials.toml`](credentials-toml.md), falling back to the
environment of the process running the agent — `ANTHROPIC_API_KEY`,
`OPENAI_API_KEY`, `OPENROUTER_API_KEY`, or `GEMINI_API_KEY` /
`GOOGLE_API_KEY`.

## Defaults

User-level cost and retry limits, inherited by every project that does not set
its own:

```toml
[defaults]
max_cost_usd = 10.0
warn_threshold = 0.8
max_validation_retries = 3

[defaults.jobs.review]
max_cost_usd = 1.0

[defaults.jobs.research]
max_validation_retries = 0
```

| Key | Type | Built-in | Notes |
| --- | --- | --- | --- |
| `max_cost_usd` | float | `5.00` | Hard budget per job; the run is cancelled when reached. |
| `warn_threshold` | float | `0.80` | Fraction of the budget at which the agent gets a soft warning. **User-level only** — there is no per-project knob. |
| `max_validation_retries` | int | `3` | Additional agent passes after a required validation step fails. |

`[defaults.jobs.<mode>]` narrows `max_cost_usd` and `max_validation_retries` to
one agent mode: a built-in (`auto`, `implement`, `fix`, `feedback`,
`resolve-conflicts`, `review`, `research`) or one a repository defines under `modes:` in its
[`kvarn.yml`](kvarn-yml.md#modes).

### Interactive sessions

An interactive session (a chat) has a budget of its own. It does not use
`max_cost_usd` or a `[defaults.jobs.<mode>]` block, whichever mode the chat runs
in, because a chat of many turns spends on a different scale than one job run.

```toml
[defaults.interactive]
max_cost_usd = 20.0
max_turn_cost_usd = 5.0
max_cost_ceiling_usd = 80.0
```

| Key | Type | Built-in | Notes |
| --- | --- | --- | --- |
| `max_cost_usd` | float | `20.00` | Session total: the most all turns together may spend, across suspends and restarts. When the session reaches it, the running turn stops and no new turn starts until a client raises the total. Submitting the work that exists stays possible. |
| `max_turn_cost_usd` | float | `5.00` | The most one turn may spend. When a turn reaches it, that turn stops and the session waits; the next message starts a turn with a fresh turn budget. |
| `max_cost_ceiling_usd` | float | 4 × `max_cost_usd` | The highest value a client may raise the session total to, with `kvarn chat budget`, `/budget` in the chat, or the `RaiseSessionBudget` RPC. |
| `max_validation_retries` | int | as for a job | Additional agent passes when a submit fails a required validation step. Without a value it resolves as for a job in the session's mode. |

All values must be positive (`max_validation_retries` may be `0`). In one block,
`max_turn_cost_usd` must not be greater than `max_cost_usd`, and
`max_cost_ceiling_usd` must not be less than `max_cost_usd`. A block that breaks
these rules is an error, and the error names the block and the key.

The agent gets the soft warning at `warn_threshold` of the session total, as in
a job. A raise replaces the session total for that session only, and the
session keeps it across suspends and restarts. After a raise, the warning can
come again at `warn_threshold` of the new total.

## Resolution order

`max_cost_usd` and `max_validation_retries` resolve in five steps, highest
precedence first:

1. `projects.<name>.jobs.<mode>` in [`projects.toml`](projects-toml.md)
2. `projects.<name>`
3. `defaults.jobs.<mode>` in this file
4. `defaults` in this file
5. the built-in fallback

`warn_threshold` resolves `defaults` → built-in.

The budget of an interactive session resolves in three steps, per key:

1. `projects.<name>.interactive` in [`projects.toml`](projects-toml.md#interactive-sessions)
2. `defaults.interactive` in this file
3. the built-in interactive default

It never falls back to the job caps. Without a configured
`max_cost_ceiling_usd`, the ceiling is 4 × the resolved `max_cost_usd`. A
ceiling from one layer that is less than a `max_cost_usd` from another is raised
to `max_cost_usd`. `max_validation_retries` has one more step: without a value
in an interactive block, it resolves with the five steps above, for the mode the
session runs in.

`report_cost_on_pr` and `report_worklog_on_pr` used to live in this file's
`[defaults]` block. They now resolve with the pull-request content they gate;
see [`forges.toml`](forges-toml.md#pull-request-content). The spelling here is
still read as the lowest layer, and kvarn logs a warning naming this file when
it takes a value from it.

Each layer is consulted per field, so setting only `max_cost_usd` on a project
leaves its `max_validation_retries` inherited.
