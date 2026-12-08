# harness log parsing

each harness entry in `machine.yaml` or `pats.yaml` may define a `parse` field containing a starlark script. pats
runs the script once per stdout line of the harness to extract tool calls, token and cost usage, turn counts, error
status, and reply text.

```yaml
opencode-openrouter:
  parse: |
    ev = json.decode(line, default = None)
    if type(ev) != "dict":
        ev = {}
    t = ev.get("type")
    part = ev.get("part", {})
    if t == "tool_use":
        out.tool(part.get("tool", ""))
    elif t == "step_start":
        out.clear()
    elif t == "text":
        out.text(part.get("text", ""))
    elif t == "step_finish":
        out.clear(next = True)
        tok = part.get("tokens", {})
        cache = tok.get("cache", {})
        reasoning = tok.get("reasoning", 0)
        out.usage(
            turns = 1,
            cost_usd = part.get("cost", 0),
            input_tokens = tok.get("input", 0),
            output_tokens = tok.get("output", 0) + reasoning,
            reasoning_tokens = reasoning,
            cache_read_tokens = cache.get("read", 0),
            cache_write_tokens = cache.get("write", 0),
        )
    elif t == "error":
        err = ev.get("error", {})
        out.error(msg = err.get("data", {}).get("message") or err.get("name") or "")
```

## execution environment

scripts run in a hermetic starlark dialect (`go.starlark.net`, `TopLevelControl: true`, `GlobalReassign: true`):

- **globals per line**:
  - `line`: the stdout line as a string, without trailing `\n` and one optional preceding `\r`.
  - `out`: builtin accumulator methods listed below.
  - `json`: starlark's `json` module (`json.decode(line, default = None)` safely handles non-json lines).
  - `re`: `re.search(pattern, s)` returning `None` or a tuple `(whole, g1, ...)` (`None` for unmatched groups), and
    `re.findall(pattern, s)` returning a list of such tuples. uses go's linear-time `regexp` (re2: no lookaround or
    backreferences), with an internal cache of up to 256 compiled patterns.
- **structure**: top-level `if`/`for` and helper `def` functions are allowed; top-level `return` is not.
- **sandbox**: no `load`, no filesystem, network, environment, clock, recursion, or `while` loops. each line runs
  under a budget of 1,000,000 execution steps.
- **stateless**: globals are not carried across lines; state lives only in `out`.
- stderr is never passed to `parse`, and `stdout.log` keeps the raw bytes unchanged.

## `out` builtins

call | effect
--- | ---
`out.tool(name)` | increments total tool calls and `tools[name]`
`out.usage(total=False, ...)` | adds to (or with `total=True`, replaces) usage fields
`out.error(v=True, msg="")` | sets `is_error` and `error` message; last call wins (`v=False` clears `msg`)
`out.text(s, sep="\n")` | appends reply piece `s`; when `sep != "\n"`, joins onto the last piece with `sep`
`out.clear(next=False)` | drops accumulated `text` pieces now, or on the next `out.text` when `next=True`
`out.final(s=None, add=False)` | records a final reply candidate (replacing prior ones unless `add=True`)

`out.usage` details:

- keyword arguments only: `turns`, `cost_usd`, `input_tokens`, `output_tokens`, `reasoning_tokens`,
  `cache_read_tokens`, `cache_write_tokens`, `premium_requests`, `ttft_ms`, `api_duration_ms`, and `total` (default
  `False`).
- with `total=True`, only the named keywords are overwritten; omitted fields stay as they are.
- every numeric value must be finite and `>= 0`. all fields except `cost_usd` must be whole integers fitting go `int`
  (floats above `2^53` are rejected). all arguments are validated before any field is updated, so an error mutates
  nothing.
- passing `cost_usd` (even `0`) sets `has_cost: true`; passing any `*_tokens` field marks tokens as reported.
- standard conventions across harnesses: `input_tokens` excludes cache reads; `output_tokens` includes
  `reasoning_tokens`; `turns` counts model round trips.

reply and summary rules:

- `out.final()` with `s=None` promotes and clears the accumulated `text` pieces (no-op if empty).
- judge reply candidates (`agent-scorers.md`) are the `final` candidates newest-first if any were recorded, otherwise
  the remaining `text` pieces joined by `\n`, otherwise empty.
- if a script only called reply methods (`text`, `clear`, `final`) and had zero parse errors, no `summary` is emitted.
  if any line failed, a summary is emitted so `parse_errors` is recorded.
- a harness with no `parse` script produces no live tool count and no `summary`; as a judge, its whole stdout is its
  reply.

## passes and framing

both passes run on the host under every sandbox driver:

- **live pass**: reads lines from the stdout tee during execution, updating the progress bar's tool count, live
  budget usage (cost, tokens, tools, turns), and error state. lines are capped at 8 MiB (excess bytes on that line
  are truncated) and an unterminated trailing line is not fed until a newline arrives.
- **post-run pass**: runs a fresh pass over `stdout.log` to produce `metadata.json`'s `summary` and judge replies. it
  reads an unterminated final line; a line exceeding 8 MiB fails the whole read (no summary is written, and a judge
  sample fails with an error verdict).

## error handling and exit-0 failures

- **compile errors**: syntax errors, `load` statements, or unknown globals fail config/machine load, naming the
  harness and line number.
- **runtime errors**: bad types, missing keys, invalid regexps, negative/NaN/overflow numbers, or hitting the step
  budget abort only that line (earlier `out.*` calls on the same line stand). each failure increments `parse_errors`;
  pats logs one warning per pair with the first failing line and total count.
- **judges**: any `parse_errors > 0` fails the judge sample with an error verdict rather than trusting partial output.
- **exit-0 errors**: some harnesses exit 0 on api or credential failures and signal the error in their output stream.
  preflight fails if the process exits non-zero or exits 0 with `is_error` still set at the end, displaying `error`
  when non-empty else the output tail. during runs, pair status still follows process exit code, while `is_error`
  prevents judges from scoring a failed reply.

## budgets and cost estimation

`budget` is accepted on every agent (`budget.md`, `budget-kinds.md`) and checked against live usage reported by
`parse`:

- harnesses that report usage per step or turn (e.g. `opencode`, `pi`, `copilot`) can stop mid-run when a cap is
  crossed; harnesses that report usage only in a final summary event (e.g. `claude` for cost, tokens, and turns, or
  `codex` on `turn.completed`) are checked when that event arrives.
- after preflight, if an agent has a cap (or the run has `--budget`) of a kind the harness did not report -- cost,
  tokens, tools (when `parse` is absent), or turns -- pats warns that the cap has nothing to check.
- for a harness using the `openrouter` model catalogue that reports tokens without `cost_usd`, pats prices the tokens
  from the model's list prices and sets `cost_estimated: true` in `summary`.

## built-in parsers

the embedded defaults (`internal/machine/defaults.yaml`) ship five scripts:

- `claude-cli-keyless`: counts `tool_use` blocks in `assistant` events' `message.content`; on each `result` event,
  replaces cumulative usage (`total = True`: turns, cost, tokens, `ttft_ms`, `api_duration_ms`), sets `is_error` and
  `error`, and appends `result` as a final candidate (`add = True`).
- `codex-cli-keyless`: on `item.completed`, counts `command_execution`, `file_change`, `web_search`, and
  `mcp_tool_call` (as `mcp:<server>/<tool>` when both are set) as tools, and records the last `agent_message` text
  with `out.final`; on `turn.completed`, sums tokens (`input_tokens` minus `cached_input_tokens`, plus
  `cache_read_tokens`, `output_tokens`, and `reasoning_tokens`; no turns or cost); tracks `turn.failed` and `error`
  with their messages.
- `copilot-cli-keyless`: counts `tool.execution_start` tools and `assistant.turn_end` turns; on `assistant.message`,
  sums `output_tokens` and records the last non-empty `content` with `out.final`; on `result`, replaces
  `premium_requests` and `api_duration_ms` (`total = True`) and flags non-zero `exitCode` as an error.
- `opencode-openrouter`: counts `tool_use`; clears text per `step_start`/`step_finish` so the last step's text is
  kept; sums per-step cost, turns, and tokens (adding `reasoning` into `output_tokens`); handles `error` events.
- `pi-openrouter`: counts `tool_execution_start`; on each assistant `message_end`, checks `stopReason` for
  `error`/`aborted` (with `errorMessage`), sums cost, turns, and tokens, and records non-empty assistant text as
  final candidates. because accounting reads only assistant `message_end` events, any usage emitted outside
  `message_end` (such as separate compaction calls, if pi reports them on another event type) is not counted.

## testing scripts

```
pats harness parse <harness> [log]
```

runs `<harness>`'s parse script over `[log]` (or stdin when omitted), loading `pats.yaml` if present in the working
directory and falling back to the machine tables otherwise. prints any failing lines with errors, the resulting
summary json, and the newest reply candidate.

## limits

- cost, token, tool, and turn accuracy depend on the harness's stdout format and its parse script.
- scripts are stateless across lines; multi-line protocols that cannot be expressed through `out.text`/`out.clear`/
  `out.final` cannot be parsed directly.
- the 1,000,000 step budget bounds starlark steps per line, not memory or regex execution cost on huge inputs.
