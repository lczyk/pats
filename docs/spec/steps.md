# steps and scripts

every lifecycle hook in `pats.yaml` and `task.yaml` uses a single shell-script field and receives context through
`PATS_*` environment variables rather than text templating.

## step fields

one field per step:

- task (and agent scorer): `stage`, `prepare`, `collect`, `prompt-cmd`
- script scorer: `score`
- sandbox: `provision`

each field holds a script string:

- if the first line starts with `#!`, pats executes the script under that interpreter (e.g. `#!/usr/bin/env python3`).
- otherwise, pats runs it under `/bin/sh -e` (a single command line like `./scripts/stage.sh` works directly).

the legacy `*-cmd` spellings (`stage-cmd`, `prepare-cmd`, `collect-cmd`, `score-cmd`, `provision-cmd`) are load
errors that name the replacement field.

### prompt slot

tasks and agent scorers take at most one of three mutually exclusive prompt fields:

- `prompt`: inline prompt text.
- `prompt-file`: path relative to the task or scorer directory.
- `prompt-cmd`: step script run after `stage` whose stdout becomes the prompt.

## no templating

`${...}` is literal text everywhere -- pats performs no string interpolation on configs or scripts (except
`${version}` in machine `clis` artefact urls; see `machine-file.md`).

to catch accidental templating mistakes, `${task}`, `${agent}`, `${scorer}`, `${sandbox}`, and `${vector}` are load
errors in every string field (including scripts, `env` values, and `dir`), except `prompt` text where literal
examples are allowed. each error names the corresponding `$PATS_*` environment variable when one exists.

## execution environment

### host steps (`stage`, `prompt-cmd`, `collect`, `score`)

by default these run on the host (or inside a sandbox when `step-sandbox` is set; see `step-sandbox.md`):

- **working directory**: the item's defining directory (`pats` root, or the task directory for a `dir` task).
- **`PATH`**: `<pats root>/bin` is prepended when that directory exists.
- **environment**: pats scrubs inherited `PATS_*` step variables and key-proxy dropped variables from the parent
  environment before applying the step's own environment, preventing nested pats runs from leaking outer values.
  vector identity is passed in `PATS_TASK_VECTOR` (task steps) and `PATS_SCORER_VECTOR` (script scorer steps),
  alongside `PATS_ROOT`, `PATS_TASK_NAME`, `PATS_AGENT_NAME`, `PATS_SCORER_NAME`, and step-specific directory vars.
- **process group**: each host step runs in its own process group, which is killed on exit or cancellation.

### in-sandbox steps (`prepare`, `provision`)

`prepare` runs inside the pair's sandbox before the agent; `provision` runs inside the image builder at `pats init`:

- pats places only the script and `<pats root>/bin` at `/pats-prepare` for `prepare` (or `<home>/.pats-prepare` under
  the host driver; removed before the agent starts) and `/pats-provision` for `provision` (removed after provisioning),
  with `bin/` prepended to `PATH`; nothing else from the host is exposed.
- a sandbox's `provision` input key hashes both the script text and the contents of `<pats root>/bin`, so editing a
  helper in `bin/` marks the pinned image stale.

### inline scripts and relative imports

inline scripts are written to a temporary file before execution. if a script needs sibling modules via relative
imports (such as a python helper module beside `scorer.py`), invoke the file directly (e.g. `score: ./scorer.py`)
instead of embedding the code inline.
