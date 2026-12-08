# cli filters

suites expand along three axes: agents, tasks, and scorers. filter flags narrow what the selected suites expand to,
without editing `pats.yaml`.

## flags

| flag | long | commands | selects |
|---|---|---|---|
| `-a` | `--agent` | `init`, `run`, `score`, `judge` | agents or agent vectors |
| `-t` | `--task` | `init`, `run`, `score`, `judge` | tasks or task vectors |
| `-s` | `--scorer` | `score`, `judge` | scorers or scorer vectors |
| `-S` | `--suite` | `init`, `run`, `score`, `judge` | suites or suite vectors |

lowercase short flags select item kinds (`-a`, `-t`, `-s`), and uppercase `-S` selects suites.

- every flag is repeatable and accepts item names or vector names. an unknown name is an error.
- filters intersect: selected suites expand to pairs first, then `-a` and `-t` narrow pairs and `-s` narrows scorers
  on those pairs.
- on `pats judge`, `-s` accepts agent scorers only; naming a script scorer is an error.
- on `pats init`, `-a` and `-t` narrow task pairs while keeping the judge sandboxes and scorer step sandboxes of the
  selected suites.
- **typo guard**: any filter value that matches nothing in the selected suites, or a combination of filters that
  leaves no pairs, is an error.

### the `-s` trap

names are per kind, so a suite and a scorer may share a name. an old habit `pats score -s x` meant suite `x`, but now
selects scorer `x` -- silently when both exist, and failing loudly as an unknown scorer when only the suite exists.

## manual suites

suites marked `manual: true` are skipped by `pats run` when `-S` is omitted; if every suite is manual, `pats run`
requires `-S`. if `-a` or `-t` match nothing in the default suites but match a manual suite, the error hints at `-S`.

`pats init`, `pats score`, and `pats judge` expand all suites (including manual ones) when `-S` is omitted.

## score merging and retired scores

`pats score` with any filter (`-S`, `-a`, `-t`, or `-s`) merges into the run's existing `scores.json` instead of
replacing it:

- scores in the filtered scope are replaced by the newly computed results; a score that now fails or returns `na` is
  dropped rather than kept stale.
- scores outside the filtered scope are preserved. any preserved score whose `(agent, task, scorer)` is no longer
  reachable in the current config is marked `retired: true`.
- pair, agent, and overall means exclude retired scores, so means match an unnarrowed score of the current config.
  if the item returns to the config later, a subsequent merge clears `retired`. `pats report` notes how many retired
  scores a run holds.
- a narrowed `pats score` whose selection reaches no score in a run errors and leaves `scores.json` untouched. under
  `-r all` or `-N <n>`, empty runs are skipped with a log line, and the command fails only if every run is skipped.

an unnarrowed `pats score` rebuilds `scores.json` from the current config (including valid stored judge verdicts, see
`agent-scorers.md`) and logs how many obsolete scores were dropped. `pats judge` always merges its settled scope into
`scores.json` under the same rules.
