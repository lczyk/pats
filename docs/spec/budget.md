# budget

budgets bound reported usage at two levels: per invocation (`--budget` on `pats run` and `pats judge`) and per pair
(`budget:` on an agent). this doc covers the lifecycle, ledger, pair stopping, cost sources, and repeat behaviour;
`budget-kinds.md` specifies the five budget kinds (`cost`, `tokens`, `tools`, `turns`, `time`), their grammar,
per-harness reporting, and warnings.

## two levels

- **invocation cap (`--budget`)**: once live plus finished usage across the invocation reaches any configured cap, no
  new pair (or judge sample) starts. running pairs finish under their own bounds. unstarted pairs leave no pair
  directory, pats logs a warning naming the cap and count of unstarted work, and the command exits non-zero
  (`ErrBudget`).
- **per-pair cap (`budget:` on an agent)**: when a running pair's live usage passes any cap on its agent, the agent
  process is cancelled, its sandbox files are synced and collected as for a timeout, and the pair ends with status
  `budget`, recording `budget_kind` and `error` in `metadata.json`.

both levels act on reported usage rather than acting as hard billing ceilings: an in-flight request finishes before
its usage arrives, and a single step can exceed a cap. the task's (or scorer's) `timeout` remains an independent
bound.

## cost sources

dollar cost comes from the harness's parse script (`harness-parse.md`), with openrouter list-price estimation as a
fallback:

- `opencode-openrouter`: `part.cost` on each `step_finish` event, streaming live.
- `pi-openrouter`: `message.usage.cost.total` on each assistant `message_end` event, streaming live.
- `claude-cli-keyless`: `total_cost_usd` on the final `result` event only. a per-agent cost cap marks a claude pair
  `budget` at the end of its run, after its work is done. (keyless subscription-billed cost is notional.)
- `codex-cli-keyless` and `copilot-cli-keyless`: report no dollar cost (`has_cost: false`), so they count as zero.
- **list-price estimation**: when a harness reports tokens and no cost for an openrouter catalogue model (`models:
  openrouter`), pats prices those tokens using the catalogue fetched during `model-preflight.md` (input, output,
  cache read, and cache write prices, defaulting missing cache prices to the prompt price). estimated cost joins live
  spend, triggers `budget` and `--budget`, and is stored as `cost_usd` with `cost_estimated: true` (prefixed with
  `~` in reports). a harness-reported cost is never replaced. under `--offline` or an unreadable catalogue, no prices
  are available and cost remains absent.

credential preflight spend is neither counted nor capped. on `pats run`, the ledger's `time` clock starts once the
preflight gate settles (`preflight-overlap.md`); on `pats judge`, it starts after preflight finishes.

## the ledger

one mutex-guarded ledger tracks `finished` usage and a `live` map keyed by active pair:

- **admission**: after taking a worker slot (`-j` / `max-parallel`), the dispatcher asks the ledger to admit the pair.
  admission fails once `finished + live` reaches any cap (`>=` for cost, tokens, tools, and turns; elapsed `>=` limit
  for a started `time` clock). the first reached kind latches so later summary adjustments never un-reach the cap.
  refused pairs record nothing and increment the not-started count.
- **live updates**: each stdout line's usage delta against the live pass's previous totals is added to the pair's live
  entry (deltas may be negative when a harness restates a total lower).
- **completion**: when a pair ends on any path (ok, nonzero, timeout, budget, infra, error, interrupt, or metadata
  write failure), the ledger moves it from `live` to `finished` in one locked step, using the post-run summary's
  counts where known and falling back to live counts when no summary exists. nothing is double-counted and observed
  spend survives missing summaries.
- **overshoot**: up to `-j` pairs can be in flight when the invocation cap latches; they finish under their own
  per-agent budgets and timeouts.

## stopping a pair

- agent execution runs on a child context (`context.WithCancelCause`) cancelled with `budgetStop` once live usage
  strictly exceeds (`>`) a per-agent cap or an agent `time` timer fires. `sync` and `collect` run on the pair's parent
  context so files still come home.
- **first cause wins**: an interrupt (ctrl-c / SIGTERM) always yields `error: interrupted` and clears `budget_kind`;
  a launch failure (`sandbox.ErrLaunch`) is never turned into `budget`; otherwise a timeout expiring first yields
  `timeout`, a budget stop firing first yields `budget`, and an agent exiting before either is judged by exit code.
- a sync failure after a budget stop appends `; sync: <err>` to `error`, as for timeouts.
- stop messages format dollars to two decimal places from `$0.01` up, and to two significant digits below `$0.01` so
  sub-cent amounts never print as `$0.00`. invocation-cap warnings print two decimals (`$%.2f`).

## invocation cap and repeats

under `--repeat` (`repeats.md`), one ledger spans all overlapping repeats. once latched, no further pair starts in any
repeat and unbegun repeats create no run directory. the warning reports partial begun repeats and unbegun repeats:

- single run: `budget $20.00 reached at $20.13: 14 pair(s) not started`
- repeats: `budget $20.00 reached at $20.13: 14 pair(s) of runs 3-4/5 and 1 more run(s) (10 pair(s)) not started`
  (`of run 3/5` for one partial repeat; `5 run(s) (10 pair(s))` if reached before the first repeat begins). because a
  pair never starts before its copy in an earlier repeat, partial begun repeats are always consecutive.
- judges: `budget $5.00 reached at $5.12: 3 judge job(s) not started`

because longest-first dispatch tends to start slow, expensive pairs early, an invocation cap can leave shorter pairs
unstarted across the begun repeats.

if a run directory creation error occurs alongside a reached budget, the budget warning is still logged, and the
directory error is returned.

## visibility

- `budget` is a pair status: counted in `-v` totals (`3 ok, 1 budget`), marked `B` in human reports, and exposed as
  `status: "budget"` with `budget_kind` in `report --json`.
- `-v` totals sum dollar spend across pairs, and the live progress bar prints a pair's spend once non-zero.

## limits

- no estimate-based refusal before starting; use `pats run -n/--dry-run` (`run-dry-run.md`) to preview cost.
- no per-task, per-suite, or per-agent-across-run cap.
- reaching `--budget` never kills already running pairs, so work already paid for is not turned into errors.
