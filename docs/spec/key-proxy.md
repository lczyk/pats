# key proxy

a sandbox can hold harness api keys inside its egress proxy instead of exposing them to the agent. the sandbox receives a per-pair placeholder for each key, and the proxy substitutes the real value on the way out, in one header, only on the harness's bound endpoints.

## threat model

- **hostile**: everything inside the agent's sandbox (the agent, harness cli, skills, workdir files, subprocesses and outbound traffic).
- **trusted**: pats, `pats.yaml`, task files, the machine file, the proxy image, the invoking user, the container/vm engine, and host steps (`stage`, `prompt-cmd`, `collect`, host `score`). when evaluating untrusted code (such as pull requests from forks in ci), run `pats.yaml` and host steps from the base branch or place steps in step sandboxes (`step-sandbox.md`).
- **trusted by design**: the api provider (`openrouter.ai`) and any tls-terminating chained upstream proxy (`chained-egress.md`).

code inside the sandbox can spend the key only through the proxy, only on bound endpoints, only while the pair runs; it cannot read or exfiltrate the real key. it can still consume quota on those endpoints, so budgets and provider-side key caps remain necessary.

## configuration

```yaml
boxes:
  kind: sandbox
  items:
    ci:
      egress:
        key-proxy: true
        allow: [github.com]
```

- `key-proxy: true` on a sandbox's `egress:` mapping (default `false`) applies to every agent running in that sandbox: task pairs, agent scorers (judges) and credential preflight. other sandboxes in the same config keep their own setting.
- **load errors** (failing closed, never falling back to real keys):
  - `key-proxy: true` with `egress` absent or `egress: none`.
  - `key-proxy: true` on the `host` driver (the agent runs beside the proxy as the invoking user).
  - an agent in the sandbox whose harness has an `auth-env` key without an `auth-bind` entry. harnesses with no `auth-env` (such as `codex-cli-keyless`, which uses a login file) are allowed.
  - a harness in the sandbox listing a bound key name in `pass-env`.
  - a `step-env` naming a bound key on a task paired with a key-proxy agent, or on a scorer grading such a pair or running in a key-proxy sandbox.
  - `auth-bind` set in a machine file or `pats.yaml` harness entry (only the built-in harness table sets `auth-bind`), or `egress.keys` set directly in `pats.yaml`.

## bindings

built-in harnesses declare where each key may be spent via `auth-bind`:

```yaml
opencode-openrouter:
  auth-env: [OPENROUTER_API_KEY]
  auth-bind:
    OPENROUTER_API_KEY: [POST openrouter.ai/api/v1/chat/completions]
pi-openrouter:
  auth-env: [OPENROUTER_API_KEY]
  auth-bind:
    OPENROUTER_API_KEY:
      - POST openrouter.ai/api/v1/chat/completions
      - {match: POST openrouter.ai/api/v1/messages, header: X-Api-Key}
```

- each binding entry is a url entry with a method prefix, a full hostname (no suffix, no ip) and a path. a plain string binds `Authorization: Bearer <key>`. a `{match, header}` mapping sends the key as that header's whole value; `header` must belong to a closed set (currently `X-Api-Key` only; `Authorization` as `header` is an error because the string form already means bearer).
- multiple entries on one endpoint with different headers are order-independent.
- pats merges each binding's entries into the pair's `allow` list, so bound hosts are tls-terminated (mitm'd) and bound methods override a `methods` posture, while explicit `deny` entries still win.

## placeholders and secret delivery

- pats draws a fresh placeholder per bound key for each pair, judge sample and preflight.
- real key requirements: printable ascii with no spaces, at most 512 bytes, and at least 16 characters after its last `-`. the placeholder preserves the prefix up to and including the last `-` (none if absent) and fills the remainder to the same length with random lowercase hex (if the remainder is lowercase hex) or alphanumeric characters. unset or empty keys get no placeholder and no binding.
- bindings (env name, placeholder, endpoints) travel in `Policy.Keys` (`omitempty`). real values travel in `PATS_EGRESS_KEYS` (json object mapping placeholder to real value) over each driver's secret channel: docker/podman pass `-e PATS_EGRESS_KEYS` with the value in the cli's environment (never argv, though it sits in the sidecar's container config where `docker inspect` / `podman inspect` exposes it while the sidecar exists, the same as the run CA key; the sandbox has no engine socket); lxd sends it via exec stdin (`envScript`); bwrap passes it to its host-side proxy child.
- the proxy refuses to start if `PATS_EGRESS_KEYS` is invalid json, misses a binding's placeholder, or holds a key failing the rules above. an older sidecar image rejects the unknown `keys` field and fails start pointing at `egress.image`.
- real key values are never written to disk, logs, audit files, `metadata.json` or error messages.

## wire behaviour

bound hosts are mitm'd and verified against upstream tls roots before substitution. for every request seen in clear (mitm or plain http):

1. **binding match**: applies only on terminated tls on port 443 where `req.Host` names port 443, with an unambiguous plain path (no `%` escapes, valid utf-8, no control characters, `len(readings(path)) == 1`) matching host, method and `admitsURL`.
2. **misuse check (before policy)**: any placeholder in the url (raw or unescaped path, query, opaque or request-uri), in any header or trailer name, or in any header value other than its bound endpoint's single bound header is refused `403` (`egress denied: key misuse`), audited `rule: key`, `reason: misuse` with placeholders masked as `<placeholder>`. on a bound endpoint, `Authorization` and `X-Api-Key` must each be absent or hold the single valid bound spend: wrong header, wrong shape, duplicate values, foreign credentials or spending two keys at once are all refused as misuse.
3. **policy evaluation**: remaining requests go through the normal egress policy (explicit `deny` still refuses).
4. **substitution**: on an allowed bound request, the placeholder is replaced with the real key in its bound header. `Accept-Encoding` is stripped so go's transport requests gzip and decodes it cleanly, and request trailers are stripped whenever keys are held (trailers arrive after the decision).
5. **response scrubbing (defence in depth)**: on bound endpoints, if the upstream response still carries a `Content-Encoding` other than `identity` (e.g. `br`, `zstd`, or unasked gzip on `Range`/`HEAD`), the proxy refuses with `502`, `reason: key-scrub`. otherwise, response headers, trailers and body have every occurrence of the real value replaced with the same-length placeholder. body scrubbing streams chunk by chunk, holding back only the longest tail that could start the real value so sse events flush immediately (on eof the held tail maps to the placeholder prefix; on upstream error it is dropped). 1xx informational responses pass unscrubbed.

the proxy does not follow redirects: a `3xx` returns to the client so an off-endpoint follow-up carries the placeholder and is refused as misuse. request bodies are not scanned, and tunnelled (non-mitm) hosts cannot be inspected (the placeholder is worthless there).

## audit, preflight, host steps and cli

- **audit and metadata**: misuse lines fold into `metadata.json` as `key_misuse` (separate from `blocked_egress`), trigger a warning when the pair ends, and appear in `pats report` (text and json, including per-judge). `key-scrub` folds into `failed_egress`. substituted requests carry `key: substituted` once the origin responds and are counted in `egress.keys_substituted`.
- **preflight**: writes its audit to a dedicated temp file outside the workdir, closes the session to drain logs, then fails if the audit is missing/unreadable (`invocation`), records any misuse (`harness`), or -- when keys were held -- records zero substituted requests (`harness`).
- **host steps**: when an agent's sandbox has `key-proxy: true`, pats strips every harness `auth-env` name from the inherited environment of `stage`, `prompt-cmd`, `collect` and host `score` (a judge's host steps follow its own sandbox). this prevents accidental leakage; host steps remain trusted.
- **cli**: `pats egress check --agent` prints held env names and bound endpoints (never values). `pats egress run --sandbox` refuses a `key-proxy: true` sandbox because the standalone proxy has no source of real keys.

## limits

- works under docker, podman, lxd and bwrap (strict snaps use docker or lxd with step sandboxes).
- `claude-cli-keyless` and `copilot-cli-keyless` declare unbound `auth-env` keys, so using them in a `key-proxy: true`
  sandbox is a load error (even when using file-based or keychain logins). `codex-cli-keyless` has no `auth-env`, so
  it loads without error and its login file is not held by the key proxy.
- a live or orphaned docker/podman sidecar holds its key in container config (visible to daemon inspect) until removed by session close or `pats clean` (the same lifetime as the run CA key).
