# harness registry and project harnesses

every harness pats runs is an entry in the `harnesses` table (`machine-file.md`). a project's `pats.yaml` can add
custom harnesses, override machine harnesses, or pin a cli version through `kind: harness` vectors.

## `kind: harness` in `pats.yaml`

a harness vector has `kind: harness`, optional `defaults`, and `items` (`dir` is not supported). an agent's `harness:`
must name a harness from the machine tables or a harness item, never a vector name.

```yaml
harnesses:
  kind: harness
  items:
    claude-cli-keyless:             # override a default's cli pin
      version: 2.2.0
      hash:
        amd64: sha256:<64 hex>
        arm64: sha256:<64 hex>
    noop:                           # non-llm baseline
      run: "true"

opencode:                           # variants sharing a cli and parser
  kind: harness
  defaults:
    cli: opencode
    parse: |
      ev = json.decode(line, default = None)
      ...
  items:
    opencode-anthropic:
      run: >-
        opencode run --model "anthropic/$PATS_MODEL" --dangerously-skip-permissions --format json --thinking
        "$(cat "$PATS_PROMPT_FILE")"
      egress:
        allow: [.anthropic.com, models.dev]
      auth-env: [ANTHROPIC_API_KEY]
    opencode-groq:
      run: >-
        opencode run --model "groq/$PATS_MODEL" --dangerously-skip-permissions --format json --thinking
        "$(cat "$PATS_PROMPT_FILE")"
      egress:
        allow: [api.groq.com, models.dev]
      auth-env: [GROQ_API_KEY]
```

overlay rules:

- each item is merged over its vector's `defaults`, then laid over the machine's `harnesses` table using the overlay
  rule in `machine-file.md`: matching an existing name merges key by key; a new name is a standalone harness and must
  provide `run`.
- absent keys keep the lower layer's value, explicit nulls (`~`) unset the key across both vector `defaults` and the
  machine entry, and `login: false` overrides `login: true`.
- there is no inheritance by name outside same-name overlays and vector `defaults`. to create a variant under a new
  name, copy from `pats machine --defaults` and share common keys in `defaults`. copied entries do not inherit later
  changes to the built-in entry.
- duplicate harness item names across vectors are a load error.
- `auth-bind` is reserved for the embedded defaults (`key-proxy.md`) and is a load error in `pats.yaml`.
- `pats.yaml` has no `clis` table; `cli`, `login`, and cli pins reference the machine's `clis` entries.
- an agent naming a harness not in the defaults, `machine.yaml`, or `pats.yaml` fails load with
  `agent "<name>": unknown harness "<harness>"`.

## project cli pins

a harness item in `pats.yaml` may pin its cli to another version using `version` and `hash` (a mapping of `arch` to
`sha256:<64 lower-case hex>`):

- `version` and `hash` must be set together, and the harness must name a `cli` present in the machine's `clis` table.
- download urls and `bin` paths still come from the machine's `clis` entry, with the item's `version` substituted into
  `${version}`. run `pats harness pin <cli> <version>` to print the `version`/`hash` block (`harness-images.md`).
- only supported architectures (`amd64`, `arm64`) are valid keys in `hash`. when one artefact serves multiple arches,
  all arches it serves must carry the same hash.
- the target sandbox's arch must be present in `hash` at `pats init`, or init fails naming the harness, cli, version,
  and arch. configs used on both architectures must list both.
- one sandbox holds one version of a cli: two harnesses whose agents share a sandbox and pin the same cli differently
  are a load error and must use separate sandboxes.
- a replaced `run` or pinned `version` must remain compatible with the entry's `parse` script (`harness-parse.md`), or
  supply an updated `parse`.

## entry-driven behaviour

everything pats does for a harness follows from its resolved table entry:

- **`model`**: required on an agent when its harness's `run` mentions `PATS_MODEL`, and optional otherwise (for
  scripts, tools, or no-op baselines). when omitted, `PATS_MODEL` is empty, `metadata.json` omits `model`, the report
  shows `-`, and dry-run cost history treats the pair normally (`run-dry-run.md`). a script file that reads
  `PATS_MODEL` indirectly is not inspected and must guard itself.
- **`effort`**: exported as `PATS_EFFORT` to every harness.
- **`budget`**: accepted on every agent and checked against what `parse` reports (`harness-parse.md`, `budget.md`,
  `budget-kinds.md`).
- **`PATS_PREFLIGHT`**: preflight runs every harness on the preflight prompt with `PATS_PREFLIGHT=1` exported, so a
  non-llm harness or one that cannot answer cheaply can exit 0 immediately.
- **no `parse`**: no live tool count, no cost, and no `summary` in `metadata.json`; as a judge, the harness's entire
  stdout is its reply (`agent-scorers.md`); preflight passes on exit 0.
- **no `cli`**: nothing is placed, stamped, or checked on the host `PATH`; whatever `run` needs must be in the image.
- **image-brought `cli`**: a `cli` name (lower-case letters, digits, hyphens) not in the `clis` table is treated as
  supplied by the image. nothing is fetched or placed for it, `version`/`hash` are load errors, and no drift warning
  is emitted; `pats init` still stamps `<cli> --version`, records it in `components`, and fails if absent, and the host
  driver still checks for it on `PATH`.
- **`models`**: validates the agent's `model` against the named catalogue (`openrouter`). when overriding an inherited
  harness to point at another provider, unset it with `models: ~`.
- **`egress`**: host-only `allow` and `deny` rules merged with the sandbox's and task's policy:
  - under an allowlisting sandbox, harness `allow` joins sandbox and task `allow`. under `default: allow`, harness
    `allow` has nothing to add. harness `deny` joins under both modes, and deny always wins regardless of source.
  - harness `allow` hosts populate the policy's `harness` list, which the `methods` posture leaves uninspected unless
    a sandbox or task adds a url rule on that host.
  - under `egress: none`, an agent whose harness has any `allow` entry is a load error; one with no `allow` is
    permitted. under a sandbox with no `egress:` block, harness `egress` has no effect.
  - `pats egress suggest` excludes the `harness` hosts recorded in each pair's `metadata.json` policy.

## built-in harnesses

built-in harnesses follow the `<cli>-<auth>` naming convention, with one default per cli for the provider pats tests
(other providers are defined as project items):

- `claude-cli-keyless` (`claude`)
- `codex-cli-keyless` (`codex`)
- `copilot-cli-keyless` (`copilot`)
- `opencode-openrouter` (`opencode`, `models: openrouter`)
- `pi-openrouter` (`pi`, `models: openrouter`): runs `pi` in print json mode with `PI_OFFLINE=1` (suppressing startup
  network fetches so only `openrouter.ai` is contacted), `--no-session`, `--approve` (trusting the workspace inside
  pats's sandbox), and `--thinking "$PATS_EFFORT"`. because pi exits 0 on failed replies, preflight checks the parse
  script's error state (`harness-parse.md`).

`pats list harnesses` displays all harnesses available to the project along with their origin (`default`, `machine`,
or `project`).

## limits

- credentials in `auth-env`, `pass-env`, and login files are visible inside the sandbox. `key-proxy: true`
  (`key-proxy.md`) protects bound `auth-env` keys only; `pass-env` variables and login files are not held by the key
  proxy.
- `pats.yaml` is trusted code: its `auth-env` and `pass-env` forward any named host variables into the sandbox, and
  its `egress` can permit outbound traffic to them.
- a project referencing a harness defined only in one machine's `machine.yaml` runs only on machines with that entry.
