# the machine file

pats stores what it knows about the harnesses and clis it drives in two yaml tables: `clis` and `harnesses`. the
binary embeds a default copy (`internal/machine/defaults.yaml`). a machine may provide an optional overlay file,
`machine.yaml`, laid over those defaults. built-in harnesses are entries in the defaults and nothing else; no go code
branches on a harness name.

the machine file holds only facts about tools pats drives -- values a pats release could have shipped, shared across
every project on the machine. it never holds per-experiment settings (agents, models, tasks, sandboxes, scorers,
egress policies), credentials, or switches for pats's own behaviour.

## file location

- default path: `$XDG_CONFIG_HOME/pats/machine.yaml` when `XDG_CONFIG_HOME` is set and absolute, else
  `~/.config/pats/machine.yaml` on every os (matching `cache-dir.md`, not `os.UserConfigDir`).
- optional: when absent, pats runs on the embedded defaults alone. an unreadable or invalid file is always an error.
- `--machine <path>`: reads `<path>` in place of the machine's own file for that invocation; the named file must
  exist, and the default file is not read. there is no environment variable or project-local override.
- snap: `XDG_CONFIG_HOME` points to `$SNAP_USER_COMMON/config` (`snap.md`), so the file lives at
  `~/snap/pats/common/config/pats/machine.yaml` and persists across refreshes.

the machine file is loaded by every command that reads `pats.yaml` (before loading the config), plus `pats machine`,
`pats harness pin`, and `pats harness parse`.

## schema

```yaml
clis:
  claude:
    version: 2.1.319
    login-file: .claude/.credentials.json
    artefacts:
      https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64/-/claude-code-linux-x64-${version}.tgz:
        arch: [amd64]
        hash: sha256:<64 hex>
        bin: package/claude
      https://registry.npmjs.org/@anthropic-ai/claude-code-linux-arm64/-/claude-code-linux-arm64-${version}.tgz:
        arch: [arm64]
        hash: sha256:<64 hex>
        bin: package/claude

harnesses:
  claude-cli-keyless:
    cli: claude
    run: >-
      claude --print --output-format stream-json --verbose --include-partial-messages
      ${PATS_EFFORT:+--effort "$PATS_EFFORT"} --model "$PATS_MODEL" --permission-mode bypassPermissions
      "$(cat "$PATS_PROMPT_FILE")"
    egress:
      allow: [.anthropic.com, .claude.com]
    auth-env: [ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN, CLAUDE_CODE_OAUTH_TOKEN]
    login: true
    pass-env: [ANTHROPIC_BASE_URL]
    parse: |
      ev = json.decode(line, default = None)
      ...
```

### `clis`

each key is the executable's name on `PATH` (lower-case letters, digits, and `-`). a cli must respond to
`<cli> --version` with a line containing an `x.y.z` version (`harness-images.md`).

- **`version`** (required): the pinned version for the artefacts below.
- **`artefacts`** (required, at least one): mapping of `http`/`https` download url to artefact spec. every url must
  contain `${version}`, which pats substitutes with the version (nothing else in the file is templated). under each
  url:
  - **`arch`** (required): list of target architectures (`amd64`, `arm64`). no two artefacts of a cli may claim the
    same arch.
  - **`hash`**: `sha256:<64 lower-case hex>`. `sha256` is the only supported hash kind. omitting `hash` is valid at
    load so `pats harness pin` can compute it, but `pats init` refuses to place an unhashed artefact.
  - **`bin`**: relative path of the executable inside a gzipped tar archive. omit when the downloaded file is the
    executable itself.
- **`login-file`**: relative path under `$HOME` where the cli stores its login file. the host copy comes from that
  path under the user's home, or from `PATS_<CLI>_AUTH_PATH` (cli name upper-cased, `-` replaced with `_`).
- **`home-env`**: mapping of environment variable name to relative path under the harness home (e.g.
  `CODEX_HOME: .codex`), applied to every harness using that cli.

### `harnesses`

each key is a harness name (lower-case letters, digits, and `-`).

- **`run`** (required): one-shot shell script (`steps.md`) invoked with the agent's `PATS_*` variables.
- **`cli`**: name of an entry in `clis`, or of an executable the image brings itself (`harness-registry.md`). omit
  when the harness has no cli to place, stamp, or look up on the host.
- **`egress`**: `allow` and `deny` lists of hosts only (hostname, `.suffix`, or `host:port`; paths, methods, and
  regexps are load errors). joined with sandbox and task egress policies (`harness-registry.md`).
- **`auth-env`**: host environment variable names forwarded into the sandbox when set, counted as credentials.
- **`login`**: boolean (default `false`). when `true`, copies the cli's `login-file` into the harness home; requires
  a `cli` that defines `login-file`.
- **`auth-hint`**: custom text shown in the missing-credential warning; defaults to listing `auth-env` and the login
  file.
- **`pass-env`**: host environment variable names forwarded when set, not counted as credentials (e.g. base urls).
- **`parse`**: starlark script reading stdout line by line (`harness-parse.md`).
- **`models`**: model catalogue name (`openrouter`) used to validate agent models; omit to skip catalogue checks.

two additional keys exist on harness entries but are rejected in `machine.yaml`:

- **`auth-bind`**: built-in defaults only (`key-proxy.md`).
- **`version`** and **`hash`**: project-level cli pin keys allowed only in `pats.yaml` (`harness-registry.md`); a
  machine pins clis in `clis`.

with neither `auth-env` nor `login: true`, a harness requires no credentials and emits no credential warning.

## defaults

the embedded defaults (`internal/machine/defaults.yaml`) ship five clis (`claude`, `codex`, `copilot`, `opencode`,
`pi`) and five harnesses (`claude-cli-keyless`, `codex-cli-keyless`, `copilot-cli-keyless`, `opencode-openrouter`,
`pi-openrouter`). per-release pin updates edit `clis` in `internal/machine/defaults.yaml`.

## overlay and validation

the same overlay rule applies when laying `machine.yaml` over the defaults and when laying `pats.yaml` `kind: harness`
items over the machine tables (`harness-registry.md`):

- **existing name**: merges key by key. each key set replaces that key's whole value (including `egress` and
  `artefacts`); omitted keys keep their values from below.
- **new name**: added as a complete entry (a new harness needs `run`; a new cli needs `version` and `artefacts`).
- **explicit null** (`parse: ~`): unsets the key and stays unset through higher layers.
- **version with artefacts**: setting `version` on an existing `clis` entry without also setting `artefacts` is an
  error, because the previous version's hashes would fail every fetch. updating `artefacts` alone (e.g. to point at a
  mirror) is allowed.
- nothing removes an entry, and there is no inheritance between differently named entries.

the merged tables are validated as a whole before any command proceeds:

- unknown top-level tables, unknown keys (including nested keys), and duplicate keys are errors.
- variable names in `auth-env`, `pass-env`, and `home-env` must be valid shell identifiers, must not be `HOME` or
  `PATS_*`, and must appear at most once across all three.
- `login-file`, `home-env` values, and `bin` paths must be local relative paths that stay inside their base.
- `parse` scripts must compile, `models` must name a known catalogue, and `egress` entries must be host-only.
- a cli missing an artefact for an architecture is valid at load and fails only at `pats init` if that arch is needed.

every error reports the file, line number, and entry name, and aborts the command; a broken machine file is never half
applied.

## inspection and provenance

- **`pats machine`**: prints the effective `clis` and `harnesses` tables as yaml, headed by a comment naming the
  machine file path and whether it exists or changes anything. `pats machine --defaults` prints the embedded defaults
  verbatim for copying entries.
- **`pats harness pin <cli> <version>`**: fetches the cli's artefacts for all architectures (`amd64`, `arm64`), caches
  them, and prints both the `clis` yaml snippet (for `machine.yaml` or defaults) and the `version`/`hash` snippet
  (for a `pats.yaml` harness item). see `harness-images.md`.
- **`pats list harnesses`**: lists every available harness and where it comes from (`default`, `machine`, or
  `project`).
- **`pats init` and `pats run`**: log one info line whenever `machine.yaml` changes or adds anything, naming each
  changed dotted key and added entry.
- **`metadata.json`**: records `harness_from` (`default`, `machine`, or `project` -- the last layer that set any key
  of the harness or its cli) and `harness_hash` (`sha256:<hex>` of the resolved harness definition plus its cli's
  `version`, `login-file`, `home-env`, and per-arch `arch`/`hash`/`bin`, excluding download urls). `image`,
  `components`, and `placed` record what was actually in the image (`harness-images.md`).

## project boundary and trust model

- **projects have no `clis`.** a `pats.yaml` lays its `kind: harness` items over the machine's `harnesses` table
  (`harness-registry.md`) and cannot declare or override `clis` (`artefacts`, `login-file`, `home-env`). a project
  can pin a cli (`version` and `hash` on a harness item) and request its login (`login: true`), but cannot choose
  download urls or which file is copied out of `$HOME`. a project-specific cli not in `machine.yaml` must be
  installed via `provision` or added to each machine's `machine.yaml`.
- **`pats.yaml` trust boundary.** a `pats.yaml` is trusted as the scripts it names are: its harness `auth-env` and
  `pass-env` forward whichever host environment variables it lists into the sandbox (except keys held by a key proxy,
  which `key-proxy.md` refuses in `pass-env` and `step-env`), and its `egress` allows them out -- the same trust
  model as `step-env`.

## limits

- overrides in `machine.yaml` do not expire; a changed key masks future updates to that key in newer pats releases
  (the info line on `init`/`run` serves as the reminder).
- unknown keys are load errors, so a key renamed in a later pats release requires editing `machine.yaml`.
- changing a cli pin in `machine.yaml` affects every project on the machine that does not pin the cli itself.
