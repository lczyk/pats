# report

`pats report [-r <run> | -N <n>] [--json]` presents a scored run's results for humans (a tasks x agents pivot) or
scripts (a single json document). it reads run artefacts only and does not load `pats.yaml`.

## command behaviour

- `-r <run>` selects one run (latest by default); `-N/--runs <n>` aggregates the latest `n` runs (`repeats.md`). the
  two flags do not combine.
- with `--json`, stdout carries the json document and nothing else (no header line, colour, or table). warnings and
  errors go to stderr, exiting non-zero with empty stdout so piping to `jq` is safe.
- missing `scores.json` fails with `no scores for <run> (run \`pats score\` first)`.
- `report --json` is the stable machine interface. `scores.json` and `metadata.json` are internal state files whose
  schema may change between versions.

## json document (version 1)

single-run reports (and `-N 1`) emit document version 1:

```json
{
  "version": 1,
  "run": {"name": "003-20260621-fluffy-bunny", "dir": "/abs/path/.pats/runs/003-20260621-fluffy-bunny"},
  "overall": 0.82,
  "agents": [
    {"name": "claude-opus", "mean": 0.9, "failed_pairs": 0}
  ],
  "pairs": [
    {
      "agent": "claude-opus", "task": "slicer-libc6", "mean": 0.75,
      "status": "ok", "error": null, "budget_kind": null, "duration_s": 312.4,
      "turns": 41, "input_tokens": 1203, "cache_read_tokens": 118520, "cache_write_tokens": 9310,
      "output_tokens": 8812, "reasoning_tokens": null, "cost_usd": 0.41, "cost_estimated": false,
      "premium_requests": null, "denied_egress": [], "blocked_egress": [],
      "egress_enforced": true,
      "timings": {"start_s": 2.1, "sync_s": 0.4, "close_s": 0.3, "total_s": 315.2}
    }
  ],
  "scores": [
    {"agent": "claude-opus", "task": "slicer-libc6", "scorer": "builds", "score": 1}
  ],
  "judges": [
    {
      "name": "sonnet-judge", "judgements": 12, "failed": 0, "na": 1, "samples": 12,
      "cost_usd": 0.18, "output_tokens": 4200, "duration_s": 84.5, "advisory_samples": 0
    }
  ]
}
```

- **`version`**: integer schema version. adding fields does not bump `version` (consumers should ignore unknown
  fields); renaming, removing, or changing a field's meaning bumps it.
- **`run`**: `name` (basename) and `dir` (absolute path).
- **`overall`**: unrounded mean of non-null agent means (`null` if none).
- **`agents`**: one entry per agent present in `pairs`, sorted by name, with unrounded `mean` (mean of its pairs'
  means, or `null`) and `failed_pairs` (pairs no judge could grade, `null` when absent).
- **`pairs`**: union of pair directories with `metadata.json` and scored pairs, sorted by `(agent, task)`. directories
  are listed with `os.ReadDir` (never globbed, skipping dot-prefixed dirs like `.judge`). unreadable or malformed
  `metadata.json` warns on stderr and keeps the pair with `null` run fields.
  - `status`: `"ok"`, `"nonzero"`, `"timeout"`, `"budget"`, `"infra"`, `"error"`, or `null`.
  - `budget_kind`: `"cost"`, `"tokens"`, `"tools"`, `"turns"`, `"time"`, or `null`.
  - `cost_usd`: `null` unless `has_cost`; `cost_estimated` is `true` when pats priced tokens from openrouter list
    prices (`budget.md`).
  - `denied_egress`, `blocked_egress`: `[]` when empty on a pair with metadata, `null` when metadata is missing;
    `key_misuse` is omitted when empty.
  - `egress_enforced`: `false` under advisory egress (such as the host driver), `true` when enforced, `null` when
    absent or no egress policy applied.
  - `timings`: wall-clock breakdown in seconds (`stage_s`, `start_s`, `prepare_s`, `gate_s`, `sync_s`, `close_s`,
    `collect_s`, `total_s`), omitting steps that did not run or took under `0.01s`; `null` when absent.
- **`scores`**: every score in `scores.json`, sorted by `(agent, task, scorer)`. failed or `na` scorers have no
  entry. scores kept across a narrowed merge for removed config items carry `retired: true` and are excluded from all
  means (`cli-filters.md`).
- **`judges`**: per judge agent from `.judge/` verdicts and sample metadata, sorted by name (`agent-scorers.md`),
  carrying `judgements`, `failed`, `na`, `samples`, `cost_usd`, `output_tokens`, `duration_s`, `advisory_samples`,
  and optional `key_misuse`.

### unknown vs zero and token semantics

the summary scanner stores absent numeric counts as `0`, so `report --json` maps `0` to `null` for `turns`, all token
counts, and `premium_requests`. all counts are `null` when a pair has no summary (including when a scanner error such
as a line exceeding the 8 MiB buffer invalidates the summary rather than leaving a partial count).

token counts share one meaning across harnesses:

- `input_tokens`: non-cached input tokens, excluding cache reads and cache writes.
- `cache_read_tokens`, `cache_write_tokens`: prompt cache reads and writes.
- `output_tokens`: all model-generated tokens, including reasoning (added in for harnesses that report reasoning
  separately).
- `reasoning_tokens`: the reasoning subset of `output_tokens`, where reported.
- `premium_requests`: copilot's billing unit (`null` on other harnesses).

## multi-run reports (version 2)

`pats report -N <n>` with `n > 1` outputs document version 2 (`runs`, per-pair `mean`, `sd`, `n`, and `samples`). see
`repeats.md` for the full schema and multi-run pivot rules.

## human report

prints a tasks x agents pivot sorted worst-task-first (lowest score across agents ascending, unscored tasks last,
task name breaking ties).

- each scored cell shows `0.85 [######-]` (all 7 `#` appear only at `1.00`) plus a status mark for non-ok pairs:
  `!` nonzero, `T` timeout, `B` budget, `I` infra, `E` error, `?` missing metadata. a legend prints below only the
  marks present.
- footer rows show `avg` (when more than one task exists), `failed` (when any agent has unjudgeable failed pairs),
  `cost` (prefixed `~` if any pair used estimated cost), `time`, and `overall` (when more than one task exists).
- trailing notes report advisory-egress pairs, degraded `nested: vms` pairs, key-proxy misuse, retired scores, and
  per-judge summaries.

## internal `scores.json` versioning

`scores.json` is written atomically via temp file and rename (`writeJSON`) and carries an internal format version
(currently `3`). any file with a mismatched version is treated as unscored: `pats list runs` prints `-`, and `pats
report`, narrowed `pats score`, and `pats judge` fail with `<run> was scored by an older pats: run pats score -r
<run>`. an unnarrowed `pats score` overwrites it.

## limits

- no csv, markdown, or html export formats; scripts consume `report --json`.
- no stability guarantee on `scores.json` or `metadata.json`.
