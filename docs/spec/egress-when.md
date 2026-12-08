# egress predicates

extends mapping entries in `egress.allow` and `egress.deny` (`egress-except.md`) with `when`: a starlark predicate over request headers, decoded query parameters and path readings.

## syntax and semantics

```yaml
egress:
  default: deny
  allow:
    - match: 'pypi.org/simple/**'
      when: |
        PACKAGES = ["requests", "numpy"]
        parts = req.path.split("/")
        out.match(len(parts) > 2 and parts[2] in PACKAGES)
  deny:
    - match: 'api.github.com/search/**'
      when: |
        hit = False
        for vs in req.params.values():
            for v in vs:
                if "answers" in v.lower():
                    hit = True
        out.match(hit)
```

- a mapping entry requires `match` (a url entry; a bare host is a load error suggesting `<host>/**`) and at least one of `when` or `except`. mappings are accepted in sandbox and task `egress` lists and in `pats egress run` policy files, not in machine-file harness lists.
- `when` is a top-to-bottom starlark script (one line or many) in pats's shared script runtime (`src/starlib`, with top-level control flow and global reassignment enabled, and no `load`). it receives `req`, `re` and `out` and nothing else -- no filesystem, network, clock or cross-request state.
- the script answers by calling `out.match(True)` or `out.match(False)` exactly once. calling it zero times, twice or with a non-bool value (such as a function or match tuple) is a runtime error.
- precedence is unchanged: deny entries first, then allow entries, then default. `when` narrows only its own entry.
- because `match` is a url entry, any entry with `when` triggers tls termination (mitm) on its host and requires the run CA.

## what a predicate sees

`req` is frozen for each request:

field | value
--- | ---
`req.method` | upper-cased http method
`req.scheme` | `"https"` on a terminated connection, `"http"` on plain http
`req.host` | normalised host (lowercase idna ascii, no trailing dot, or canonical ip)
`req.port` | port integer
`req.path` | current reading of the path (see below)
`req.query` | raw query string without `?`, or `""`
`req.params` | frozen dict of parameter name -> tuple of decoded values in order
`req.headers` | frozen dict of lower-cased header name -> tuple of values in order

- **repeats as tuples**: both `req.params` and `req.headers` return tuples of all values in order, since origins disagree on whether first, last or joined values win.
- **`req.params`**: decoded once on first access via `url.ParseQuery` (`+` as space). if the query fails to decode (bad escape or `;` separator), reading `req.params` raises a runtime error; predicates that read only `req.query` are unaffected.
- **`req.headers`**: headers as received from the client before proxy rewrites, excluding `host`, `transfer-encoding` and trailers. under `key-proxy: true`, headers carry the placeholder rather than the real key (misused placeholders are refused before policy evaluation).
- **case**: no case folding is applied to `req.path`, `req.query`, `req.params` or `req.headers` values. a deny predicate doing case-insensitive matching calls `.lower()` itself.
- **`re`**: exposes `re.search(pattern, s)` (first match tuple `(whole, group1, ...)` with `None` for unmatched groups, or `None`) and `re.findall(pattern, s)` (list of match tuples). backed by go's linear-time re2 engine (no lookaround or backreferences), with a compiled-pattern cache capped at 256 entries.

## path readings

`when` is evaluated alongside `match` on one path reading at a time (the readings of `docs/egress.md`), so `match` and `when` cannot be satisfied by two different readings:

- **on a deny**: iterates `denyReadings(path)` in order. for each reading that `match` matches (alone or with `?query`), runs `when` with `req.path` set to that reading. the first reading where both hold (or where `when` errors) takes the request. `when` is not called for readings `match` did not match.
- **on an allow**: iterates `readings(path)` in order. for each reading, `match` must match (or be waived via the rewrite spelling rule for `;`, `\`, `%` or lookalikes), and then `when` must return `True` with no waiver. the first failing reading ends evaluation.
- **non-text paths**: paths with invalid utf-8 or control characters have no readings; a matching deny takes them without running `when`, and no url allow admits them.

## budgets, errors and audit

- **load errors**: syntax errors, undefined names, `load` statements, blank or `null` `when`, or `when` on a bare-host `match`. typos in `req` attribute names surface at runtime.
- **step budgets**: 100,000 starlark steps per `when` call and 1,000,000 steps across all calls for one request. there is no wall-clock timeout, keeping verdicts independent of machine load.
- **fail closed per entry**: a runtime error, invalid `out.match` call or exhausted step budget closes only that entry, not the whole request. on a deny entry it counts as `True` (entry takes the request), though the entry's `except` still applies and can still spare the request; on an allow entry it counts as `False` (entry does not admit). remaining entries still run, so another allow can still admit the request rather than letting one buggy entry break unrelated traffic.
- **audit and metadata**: the first failure on a request is recorded on its audit line as `when_error: "<entry>: <message>"` (with held key placeholders masked before truncating to 200 bytes), regardless of the final verdict. when the failing entry caused the refusal, `reason` is `when-error`. `metadata.json` records the count as `when_errors`, and the pair logs one warning naming the count and first failure.
- **older custom proxy**: when a custom proxy is named (`egress.image` or `PATS_LXD_PROXY_BIN`), an older proxy fails to parse a policy containing `when` and refuses to start (failing closed).

## cli

`pats egress check` accepts repeatable `-H` / `--header 'name: value'` flags and prints `when failed: <entry>: <message>` before the verdict when a predicate errors.

## limits

- request bodies and upstream responses are not inspected; `when` sees request headers and url only.
- every mapping requires a `match` (no host-less global `when` entries), `except` items are strings only (no `when` inside `except`), and there is no shared helper file (`predicates` / `predicates-file`).
- step budgets bound starlark steps, not memory or wall time inside a single builtin call.
