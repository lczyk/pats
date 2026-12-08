# per-agent preflight failures

`pats run` checks every distinct selected agent rather than stopping at the first failure, classifies each failure by cause, and drops only the failed agents when the failure is scoped to an agent or its sandbox.

for how preflights overlap with pair setup and settle the run-wide gate, see `preflight-overlap.md`.

## outcomes

after every agent's preflight settles (in selection order):

- **all pass**: the run proceeds normally.
- **some fail with `harness` or `place` failures only**: passing agents run normally; failed agents are dropped. every pair of a dropped agent is removed from the scheduler or cancelled in setup/at the gate, its sandbox is closed, and its pair directory is removed (leaving no pair dir). the run exits with `ErrPreflight` wrapping all agent failures.
- **any `invocation` failure, every agent failing, or `--strict-preflight`**: fatal -- the gate never opens, all in-flight pair setups are cancelled, no agent runs, empty run directories are removed, and the run returns `ErrPreflight` wrapping every failure. `--strict-preflight` still checks all agents before failing so every failure is reported together.

an interrupt (ctrl-c / sigterm) stops preflight immediately and ends the run with `ErrInterrupted`.

## failure classification

each failure is classified by the site in `preflightAgent` where it occurred (never by matching error text):

kind | causes | effect
--- | --- | ---
`harness` | harness cli missing from host `PATH` (for host-cli drivers), harness exec error / timeout / non-zero exit / stream error, or key-proxy audit showing placeholder misuse or zero substituted requests when keys were held | drops agent
`place` | sandbox `Start` failure (after any `lxd-retry.md` retries), `HandOver` failure, or `Session.Close` failure | drops agent
`invocation` | sandbox resolution failure, temp dir creation failure, `newHarness` error, writing prompt file failure, or missing/unreadable key-proxy audit file | fails run

once a preflight session starts, `preflightAgent` always closes it and (under `key-proxy: true`) reads its audit even if the harness already failed. if a single check hits multiple failures, worst kind wins: `invocation` > `place` > `harness`, so a run-wide invocation error is never masked by a harness error.

## reporting and error precedence

- **not-started semantics**: dropped pairs have no pair directory (the same representation as a budget stop in `budget.md`), so `pats score` and `pats report` do not count them against agents that ran. no separate dropped-agent metadata file is written.
- **logging**: on the non-fatal path (partial drop, `c.fatal == nil`), each agent's failure is logged as an error
  once gated pairs have stopped, and at the end of the run pats logs:
  `WARN preflight failed for <agent> (<kind>), ...: <N> pair(s) not started`
  (with ` over <R> runs` when `--repeat > 1`). `<N>` counts all requested pairs of dropped agents across all repeats; if a budget stop also occurs, dropped agents' pairs are excluded from the budget's not-started count so no pair is double-counted. on fatal preflight paths, the run returns `ErrPreflight` directly (wrapping all failures) without emitting those per-failure error lines or the closing warning.
- **return error precedence** (all applicable warning lines are still logged): `ErrInterrupted` > run directory write/removal error > `ErrBudget` > `ErrPreflight`.

## scopes that stay fatal

- **step sandboxes** (`step-sandbox.md`): checked before agent preflights; any failure is fatal.
- **`pats judge`**: runs serially and all-or-nothing (no `--strict-preflight`). dropping a judge would leave stale prior scores in `scores.json` indistinguishable from fresh ones.

## limits

- credentials that expire mid-run are recorded as pair failures and do not drop later pairs.
- failed agent preflights are not retried beyond sandbox start retries (`lxd-retry.md`).
- there is no command to backfill only the pairs dropped from an incomplete run.
