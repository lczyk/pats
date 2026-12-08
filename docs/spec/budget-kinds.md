# budget kinds

`budget` on an agent and `--budget` on `pats run` / `pats judge` support five cap kinds: `cost`, `tokens`, `tools`,
`turns`, and `time`. this doc specifies the kinds, value grammar, defaults merge, per-harness reporting, and
preflight warnings; see `budget.md` for ledger mechanics, pair stopping, and repeat behaviour.

## configuration and cli

on an agent, `budget` accepts either a mapping of kinds or a bare number (shorthand for `{cost: <n>}`):

```yaml
haiku:
  kind: agent
  defaults:
    budget:
      cost: 2
      tools: 300
  items:
    haiku-claude-cli:
      harness: claude-cli-keyless
      model: claude-haiku-4-5-20251001
    haiku-opencode:
      harness: opencode-openrouter
      model: anthropic/claude-haiku-4.5
      budget:
        cost: 0.5        # overrides default cost, keeps tools: 300
        tokens: 2M
        time: 5m         # shortens the task timeout only
    bare-cost:
      harness: opencode-openrouter
      model: anthropic/claude-haiku-4.5
      budget: 1          # {cost: 1}, merged over default tools: 300
```

on the command line, `--budget` takes either a bare decimal cost or a comma-separated list of `kind=value` entries:

```sh
pats run --budget 20
pats run --budget cost=20,time=2h
pats run --budget tokens=50M
pats run --budget turns=5k
pats judge --budget cost=5,tools=2000
```

## kinds

| kind | unit | source |
|---|---|---|
| `cost` | us dollars | reported spend or openrouter list-price estimate (`budget.md`) |
| `tokens` | reported tokens | sum of input, output, cache read, and cache write tokens |
| `tools` | reported tool calls | parse script tool events |
| `turns` | reported turns | parse script turn count |
| `time` | wall-clock duration | pats's own clock |

all five kinds work on both agent `budget:` and cli `--budget`.

- **`tokens`** sums all four token buckets because harnesses and providers split cached and uncached input
  differently. it caps what the harness reports (for copilot, output tokens only) and differs from the `-v` totals
  line, which prints output tokens only.
- **`turns`** follows each harness's round-trip count (`harness-parse.md`), so a turn cap is consistent within one
  harness and approximate across harnesses.
- **`time` on an agent** caps the agent step alongside the effective timeout (`10m` default for tasks, `5m` for
  judges, none at `0`). only a `time` strictly below the effective timeout starts a budget timer; when equal or
  higher, the task or scorer timeout wins and yields `timeout`. under `timeout: 0`, the agent's `time` is the only
  deadline.
- **`time` on `--budget`** is an admission deadline measured from the end of preflight across all repeats or judged
  runs. running pairs finish under their own bounds.
- **`tokens`, `tools`, and `turns` on `--budget`** are summed across finished and live pairs, just like `cost`.

## what each built-in harness reports

when counts arrive determines whether a cap stops a pair mid-stream or only at completion:

| harness | tools counted | tokens reported | tokens arrive | turns arrive |
|---|---|---|---|---|
| `claude-cli-keyless` | on `assistant` `tool_use` | all four | on final `result` | on final `result` |
| `codex-cli-keyless` | on `item.completed` | input, output, cache reads | on `turn.completed` | never |
| `copilot-cli-keyless` | on `tool.execution_start` | output only | per `assistant.message` | per `assistant.turn_end` |
| `opencode-openrouter` | on `tool_use` | all four | per `step_finish` | per `step_finish` |
| `pi-openrouter` | on `tool_execution_start` | all four | per assistant `message_end` | per assistant `message_end` |

- `tools` stops every built-in harness mid-run (on codex, once a call completes; hanging calls remain bounded by the
  task timeout).
- `tokens` and `turns` stop `opencode-openrouter`, `pi-openrouter`, and `copilot-cli-keyless` mid-run. `claude-cli-keyless`
  reports both only on its final `result` (marking the pair `budget` at completion), and `codex-cli-keyless` reports
  tokens on `turn.completed` and no turns at all.
- custom harnesses report whatever their `parse` script emits; a harness without `parse` reports none of these counts.

## values, grammar, and defaults merge

- **`cost`**: finite number `> 0` and `<= 1e6`. in yaml, `!!int` or `!!float`. on `--budget`, plain decimal syntax
  only (`^(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)$`; scientific and hex forms like `1e2` or `0x10` are rejected).
- **`tokens`, `tools`, `turns`**: whole integer `> 0` and `<= 1e12`. accepts decimal suffixes `k` (`1e3`), `m`
  (`1e6`), and `g` (`1e9`), case-insensitive, after a decimal number, evaluated with exact rational arithmetic so the
  product must be an integer (`20k`, `1.5M`, `2g` are valid; `1.2345k`, `20kb`, `20Ki`, `1e3`, `2000000.0`, `0`, `-5`
  are errors). in yaml, plain integers or suffixed strings work.
- **`time`**: go duration string `> 0` (for example `90s`, `5m`, `2h30m`).
- unknown kinds (even when set to null), wrong types, out-of-range values, duplicate cli kinds, empty `--budget`, or
  missing values are errors naming the kind at config load or flag parsing.
- `budget: {}` or a mapping where every kind is null means no cap.
- **defaults merge**: `budget` merges key-by-key over vector `defaults`, like `env`. a bare number on either side is
  normalised to `{cost: <n>}` before merging. setting `kind: ~` unsets one kind; `budget: ~` unsets all kinds.

## check order, final counts, and messages

- **per-pair check order**: `cost`, `tokens`, `tools`, `turns` (`time` uses its own timer). the first kind strictly
  exceeded (`>`) sets `budget_kind` and cancels the agent context once. `metadata.json` records `budget_kind` and an
  exact `error` string:
  - `cost $2.04 passed its budget $2.00`
  - `tokens 2013456 passed its budget 2000000`
  - `tools 301 passed its budget 300`
  - `turns 51 passed its budget 50`
  - `time 5m0s reached its budget 5m0s` (elapsed rounded to 1s, or 1ms under 1s)
- **invocation check order**: `cost`, `tokens`, `tools`, `turns`, `time`. the first kind reached (`>=`) latches and
  is named in the warning, e.g.:
  - `budget tokens 50000000 reached at 50213456: 14 pair(s) not started`
  - `budget time 2h0m0s reached at 2h0m0s: 14 pair(s) of run 3/5 and 2 more run(s) (20 pair(s)) not started`
  - `budget tools 2000 reached at 2013: 3 judge job(s) not started`
- **live vs summary**: per-pair cap stops are decided on live counts only. when a pair ends, post-run summary counts
  replace live counts in the ledger where known (`cost` when `has_cost`, `tokens` when any token count was reported,
  and `tools`/`turns` whenever a summary exists); without a summary, live counts stand.

## preflight warnings

after an agent passes preflight, pats warns once per configured kind (covering both agent `budget:` and cli
`--budget`) that its harness cannot report:

- `cost` (no cost seen in preflight): `agent X reports no cost: its budget has nothing to check`
- `tokens` (no token field seen in preflight, zero included): `agent X reports no tokens: its tokens budget has nothing to check`
- `tools` (harness has no `parse` script, since preflight calls no tools): `agent X reports no tool calls: its tools budget has nothing to check`
- `turns` (zero turns counted in preflight, since preflight takes at least one turn): `agent X reports no turns: its turns budget has nothing to check`

`time` is always enforceable and never warns.

## json representation

- `report --json` includes `budget_kind` (`string | null`) on each pair (version 1) and sample (version 2).
- `pats run -n --json` includes a `budget` object on the total line (`cost_usd`, `tokens`, `tools`, `turns`, `time_s`,
  each omitted when unset, or `null` when `--budget` is absent), with `fits` evaluating `cost_usd` only and `null`
  without a cost cap (even when other cap kinds are set).

## limits

- no `premium_requests` kind.
- no binary suffixes (`Ki`, `Mi`).
- no per-agent aggregate cap across a run.
- `--budget time=...` stops admitting new work rather than killing running pairs.
