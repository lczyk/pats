# run dry run

`pats run -n/--dry-run [--json]` previews what a `pats run` invocation would execute -- pairs, sandboxes, step
sandboxes, historical cost estimates, and budget fit -- without starting sandboxes or creating a run directory.

## what runs

- takes no config lock (`.pats/lock`) and no machine lock, so it can run alongside an active `pats run`.
- loads `pats.yaml`, expands and filters suites and pairs (`cli-filters.md`), and verifies sandbox pins (`usePins`).
- runs the openrouter model check (`model-preflight.md`) unless `--offline` is set.
- lists dead-run leftovers on the selected places in read-only mode (logged under `-v`).
- skips credential preflight, step-sandbox preflight, and upstream image checks; starts no sandbox and creates no run
  directory.

## text output

prints one log line per pair, followed by a total line:

```
INFO haiku/curl  sandbox docker  est $0.04 (median of 6)
INFO sonnet/curl  sandbox docker  steps tools  est unknown (no history)
INFO codex-mini/curl  sandbox docker  est unknown (no history)
INFO 3 pair(s), est $0.04 + 2 unknown
```

- tasks with a `step-sandbox` (`step-sandbox.md`) show `steps <name>` after `sandbox <name>`.
- with `-N/--repeat <n>` (`repeats.md`), each known pair prints `est $<median> x<n> = $<total>`, and the total line
  includes `x<n>`.
- with `--budget` (`budget-kinds.md`), a cost cap appends `, under --budget $<c>` or `, not under --budget $<c>`
  (comparing `known_usd < cost`), and any non-cost caps append `, --budget also caps <kinds> (no estimate)`.

## json output

`--json` requires `-n/--dry-run`; passing `--json` alone is an error before anything runs. in json mode, stdout holds
only newline-delimited json objects (one per pair, then one total), while warnings and `-v` lines go to stderr:

```json
{"agent": "haiku", "task": "curl", "sandbox": "docker", "estimate_usd": 0.04, "samples": 6, "unknown": null, "repeat": 1, "estimate_total_usd": 0.04}
{"agent": "sonnet", "task": "curl", "sandbox": "docker", "steps": "tools", "estimate_usd": null, "samples": 0, "unknown": "no history", "repeat": 1, "estimate_total_usd": null}
{"total": true, "pairs": 3, "executions": 3, "known_usd": 0.04, "unknown_pairs": 2, "budget": {"cost_usd": 20, "time_s": 7200}, "fits": true}
```

- pair objects carry `agent`, `task`, `sandbox`, optional `steps`, `estimate_usd`, `samples`, `unknown` (`"no
  history"` or `null`), `repeat`, and `estimate_total_usd`.
- the total object carries `total: true`, `pairs` (distinct pairs), `executions` (`pairs * repeat`), `known_usd`,
  `unknown_pairs` (distinct pairs with no estimate), `budget` (`null` when no `--budget` is passed, or an object with
  whichever of `cost_usd`, `tokens`, `tools`, `turns`, and `time_s` are set), and `fits` (`known_usd < cost_usd`, or
  `null` when no cost cap is set).

## cost estimates and history matching

- **estimate**: the median `summary.cost_usd` across matching historical pairs with `has_cost: true`, regardless of
  pair status. `samples` is the count of those cost-bearing matching pairs. harnesses that report no cost leave no
  cost samples and show as `unknown (no history)` rather than `$0`.
- **matching**: a past pair matches when its `metadata.json` has the same agent name, task name, harness, model, and
  effort as the current config. metadata predating the `model` field matches nothing. (when `provider-pinning.md`
  lands, the provider block will join the match key.)
- **history walk**: reads every numbered run directory under `.pats/runs/` via `sortedRunNames` (skipping the `latest`
  symlink so runs are never counted twice). a missing `.pats/runs/` directory yields empty history. a pair directory
  without `metadata.json` is skipped silently; malformed json warns once naming the file and is skipped; any other
  read error aborts the dry run with that path.

## limits

- estimates come strictly from past cost history; pats does not estimate dollars from price lists because it has no
  token-volume estimate per task.
- non-cost budget caps (`tokens`, `tools`, `turns`, `time`) are reported on the total line without a fit estimate.
