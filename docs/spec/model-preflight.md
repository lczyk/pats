# model preflight

before creating a run directory or starting any sandbox, `pats run` validates the models of selected agents whose harness declares `models: openrouter` (currently `opencode-openrouter` and `pi-openrouter`; agents with an empty `model` are skipped) against openrouter's public model catalogue.

why before sandboxes and credential preflight: a typo'd or retired model id would otherwise fail only after spinning up a sandbox (minutes on a cold lxd server), and a model without tool support passes the trivial one-word credential preflight only to fail every pair in prose after staging and booting sandboxes.

## checks and pricing

pats performs a single unauthenticated `GET <base>/models` from the host (outside any sandbox or egress policy), bounded by one 10s timeout. the base url defaults to `https://openrouter.ai/api/v1` and can be overridden via `PATS_OPENROUTER_URL`.

for each distinct openrouter agent in the selection:

- **model exists**: strips openrouter routing shortcuts (`:nitro`, `:floor`, `:online`, `:exacto`) from any position after the base id while keeping catalogue variants (`:free`, `:extended`, `:thinking`, ...) in order (e.g. `x/y:nitro:free` resolves to `x/y:free`). the resolved id must match a catalogue `data[].id` entry exactly; the agent still runs with its original model string. a missing id fails as a load error listing up to three closest catalogue ids by edit distance.
- **tool support**: the catalogue entry's `supported_parameters` must include `"tools"`. models without tool support fail as a load error naming the agent and model.
- **list prices**: extracts `pricing.prompt`, `pricing.completion`, `pricing.input_cache_read` and `pricing.input_cache_write` (defaulting missing cache prices to prompt price) so pair summaries and budgets can estimate cost when a harness reports tokens without cost (`budget.md`).

## execution order and error handling

- runs in `Run` right after image pin resolution (`usePins`) and before dead-run sweeping, `--dry-run` exit, step-sandbox checks, run directory creation and credential preflight.
- runs once per invocation (before the first repeat under `--repeat`, and also under `pats run --dry-run`). skipped under `--offline`.
- **fetch or parse failure**: timeouts, non-200 responses, malformed json or a missing `data` array log `WARN model check skipped: <why>` and let the run proceed.
- **interruption**: parent context cancellation (ctrl-c / sigterm) is not swallowed; the run stops immediately as interrupted without creating a run directory.

## planned: provider-pin endpoint check (unbuilt)

not yet built; waiting on `provider-pinning.md`. once agents carry an openrouter `provider:` block, model preflight will also check pinned endpoints before starting sandboxes:

- fetch `GET <base>/models/{author}/{slug}/endpoints` once per distinct pinned model, concurrently, within the same 10s budget.
- match slugs by provider only (the prefix before `/` of the slug against the prefix before `/` of an endpoint's `tag`, e.g. `deepinfra/fp8` -> `deepinfra`, `openai/priority` -> `openai`) so pats errs on passing rather than replicating openrouter's tier and alias rules; credential preflight runs pinned and catches finer mismatches.
- every slug in `order` and `only` must match some endpoint's provider, else a load error naming the provider.
- at least one matching endpoint must survive the pin block and take tools (`supported_parameters` contains `"tools"`, or any `supports_tool_choice` flag is true, covering azure endpoints), else a load error. `only` and `quantizations` always restrict; `order` restricts only when `allow-fallbacks: false`.
- quantisations match exact values plus openrouter's folded families (`fp8` includes `mxfp8`; `fp4` includes `mxfp4` and `nvfp4`); an endpoint with no `quantization` matches only when `quantizations` is empty.
- an endpoint list that cannot be fetched or parsed logs a warning for that agent rather than failing as a missing provider.

## limits

- openrouter catalogue only; other harnesses (claude, codex, copilot) have no public catalogue and are validated by credential preflight.
- no cross-run caching (one request per run is cheap and a cache would hide newly retired models), no per-key `/models/user` check (credential preflight verifies key access), and no context-length or price validation.
