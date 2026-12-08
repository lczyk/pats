# repeats

repeats run a selection multiple times in one invocation, score several runs in sequence, and aggregate their results
into per-pair means and standard deviations.

## flags

- **`pats run -N/--repeat <n>`**: runs the selection `n` times in one invocation, producing one ordinary run directory
  per repeat under `.pats/runs/`. repeats overlap in a single queue.
- **`pats score -N/--runs <n>`**: scores the latest `n` runs in turn.
- **`pats report -N/--runs <n>`**: aggregates and reports the latest `n` runs together.

on `pats judge`, `-N/--repeat` repeats samples per judgement while `--runs` (long-only) selects the latest `n` runs
(`agent-scorers.md`).

`n` must be an integer `>= 1`, validated before any side effect. `-N/--runs` does not combine with `-r/--run`.

## run execution model

work in `pats run` splits into invocation-wide setup and per-repeat artefacts:

- **once per invocation**: signal context, config lock (`.pats/lock`), process lease and shutdown, config load and
  selection, pin checks (`usePins`), openrouter model check (`model-preflight.md`), dead-run sweep, history read,
  step-sandbox preflight, concurrent agent preflight behind the preflight gate (`preflight-overlap.md`), upstream
  image checks, budget ledger (`budget.md`), and worker pool size (`-j`, with auto clamped to `[1, 8]`).
- **once per repeat**: its run directory, its pairs, and its `-v` totals line.

### single queue and longest-first dispatch

all `n * pairs` items share one queue (`internal/sched`) and one `-j` worker pool, with per-sandbox `max-parallel`
caps enforced across every repeat. a pair blocked by its sandbox cap does not block a later pair on another sandbox.
single runs (`-N 1`) use the exact same dispatcher.

one dispatcher goroutine owns the queue so dispatch order is strictly preserved. it ranks pairs longest-first so slow
pairs start early instead of straggling alone at the tail:

- **estimate key**: `(agent, task, harness, model, effort)`, matching `run-dry-run.md` (when `provider-pinning.md`
  lands, the provider block will join this key). every repeat of a pair shares one estimate.
- **samples**: `duration_s` from completed pairs whose status is `ok`, `nonzero`, `timeout`, or `budget` (`error`,
  `infra`, and empty status are excluded; `has_cost` is not required).
- **history**: primed once from median `duration_s` across `.pats/runs/`. unreadable run directories or malformed
  metadata are skipped silently; missing `.pats/runs/` is empty history.
- **live refinement**: once any pair of a key completes in this invocation, the median of this invocation's samples
  replaces its historical median. any currently running pair of that key raises its estimate to at least its elapsed
  wall time.
- **timeout cap**: estimates are capped at the pair's effective agent timeout (`min(task timeout, agent time budget)`;
  uncapped when task `timeout: 0` and no agent `time` cap is set).
- **order**: unknown keys (no history, no completed sample, none running) rank first, then longest estimate, then
  earlier repeat, then selection order.

because every repeat shares one estimate and ties go to the earlier repeat, a pair never starts before its copy in an
earlier repeat, run directories are created in repeat order, and any incomplete repeats at a stop are consecutive.
under `-v`, the dispatcher logs `dispatch: longest first, history for <k> of <m> pair(s)`.

### starting a pair

the dispatcher starts each pair in three steps:

1. check context cancellation; stop starting pairs once cancelled.
2. admit through the budget ledger (`budget.md`); refusal stops the queue and drops all remaining queued pairs.
3. lazily create the repeat's run directory on its first admitted pair. if directory creation fails, the admitted pair
   leaves the ledger with zero usage, counts as not started, and stops the queue (the directory error is returned,
   while any reached budget warning is still logged).

a pair admitted at step 2 is started: a ctrl-c or budget cap reached after step 2 does not take it back (it runs into
the cancelled context, or finishes under the cap reached by others). if every pair of a begun repeat is discarded at
the preflight gate (`preflight-overlap.md`), that empty run directory is removed when the invocation finishes.

### concurrent identical pairs

overlapping repeats can run the same `(agent, task)` concurrently. each instance has its own run directory, workdir,
agent home, and sandbox. task host scripts (`stage`, `prompt-cmd`, `collect`) run in the shared task directory, so
scripts touching shared host resources should scope them by `PATS_RUN_NAME` or `PATS_OUTPUT_DIR`.

### run directories, logs, progress bar, and stopping

- **run directories**: created on the repeat's first admitted pair (`INFO run 2/5: <run-name>` when `n > 1`), updating
  the `latest` symlink. unbegun repeats create no directory.
- **pair labels**: `agent/task#<repeat>` when `n > 1`, `agent/task` when `n == 1`.
- **progress bar**: one bar covering `n * pairs`; unstarted or preflight-discarded pairs are subtracted from its total.
- **repeat totals**: `-v` prints one totals line per repeat once all of its pairs have settled, prefixed `run <r>/<n>:`
  when `n > 1`, measuring wall time from its first pair's start to its last pair's end. repeats may settle out of
  order; unbegun or fully discarded repeats print no totals line.
- **stopping**: ctrl-c / SIGTERM stops starting new pairs, unwinds running pairs as interrupted, and exits 130;
  budget stops follow `budget.md`; failing pairs never stop the queue; `-n/--dry-run` with `-N` multiplies cost
  estimates without starting runs (`run-dry-run.md`).

## selecting the latest n runs

`pats score -N <n>` and `pats report -N <n>` select the last `n` entries of `sortedRunNames` (ordered by date, then
run number, skipping `latest` and non-run directories). there is no series identifier, so any run created in between
is included. fewer than `n` runs is an error.

- `score -N <n>` resolves the list up front and scores each run sequentially; under filters, runs with nothing to
  score are skipped with a log line, and any other error stops.
- `report -N <n>` requires every selected run to hold a valid current-version `scores.json`, failing on the first
  missing or incompatible run (`run <name> is not scored (pats score -N <n>)`). `-N 1` behaves identically to a
  single-run report (document version 1).

## multi-run report

for `n > 1`, `pats report -N <n>` aggregates across the selected runs:

- **attempts**: the union of pair directories (`<run>/<agent>/<task>/`, with or without metadata or scores) and scored
  pairs per run. an attempt without readable metadata has unknown status (`?`), `null` mean (if unscored), and `null`
  duration.
- **statistics**: a pair's `mean` is the mean of its attempts' non-null means, `n` is their count, and `sd` is their
  sample standard deviation (`n - 1`, `null` when `n < 2`). agent means average their pairs' means and `overall`
  averages non-null agent means, weighing each pair and agent equally regardless of `n`.
- **pivot**: cells show `mean +-sd`, adding `(n)` when a pair's `n` is below the maximum `n` across pairs. the status
  mark is the worst attempt status in rank order (`error` > `infra` > `timeout` > `budget` > `nonzero` > unknown >
  `ok`) followed by the non-ok fraction (for example `! 2/5`). the cost row sums every attempt with `has_cost` (`~`
  prefix if any is estimated, `+` suffix if any attempt lacked cost); the time row shows mean duration across attempts
  with known duration (`<m:ss> avg`). advisory-egress samples are noted below the table.

### json document (version 2)

```json
{
  "version": 2,
  "runs": [{"name": "004-20261109-fluffy-bunny", "dir": "/abs/.pats/runs/004-20261109-fluffy-bunny"}],
  "overall": 0.81,
  "agents": [{"name": "haiku", "mean": 0.8, "failed_pairs": null}],
  "pairs": [
    {
      "agent": "haiku", "task": "curl", "mean": 0.82, "sd": 0.05, "n": 5,
      "samples": [
        {
          "run": "004-20261109-fluffy-bunny", "mean": 0.8, "status": "ok", "error": null,
          "budget_kind": null, "cost_usd": 0.04, "cost_estimated": false, "duration_s": 41.2,
          "scores": {"usage-printed": 1.0}, "egress_enforced": true
        }
      ]
    }
  ]
}
```

each `samples` entry represents one attempt (including failed or unscored attempts with `mean: null`), carrying its
per-run status, `error`, `budget_kind`, `cost_usd`, `cost_estimated`, `duration_s`, `scores`, and `egress_enforced`.
retired scores are excluded from `samples[].scores`.

## limits

- no series identifier or series directory.
- no concurrent separate `pats run` invocations on the same config directory (`.pats/lock` is exclusive).
- no switchable dispatch order and no duration estimates in `--dry-run`.
- no confidence intervals or hypothesis tests in `report`.
