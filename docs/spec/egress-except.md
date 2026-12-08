# egress exceptions

extends the egress policy grammar (`docs/egress.md`) so an `allow` or `deny` entry can exclude specific paths without breaking the rule that deny always beats allow.

## syntax and semantics

an entry in `allow` or `deny` may be a mapping with `match` and `except` (and optionally `when`; see `egress-when.md`):

```yaml
allow:
  - .ubuntu.com
  - match: 'github.com/canonical/**'
    except:
      - '/canonical/answers**'
deny:
  - 'github.com/*/answers'
  - 'github.com/*/answers/**'
  - match: 'github.com/*/answers.git**'
    except:
      - 'GET /*/answers.git/info/refs?service=git-upload-pack'
```

- **`match`** is a url entry (optional method prefix, host, and path glob or `~` regexp). a bare-host `match` with `except` is a load error that suggests writing `<host>/**`, because exceptions apply to paths and bare hosts are decided at `CONNECT`.
- **`except`** is a non-empty list of url-part strings: an optional method prefix followed by a path glob (`/...`) or regexp (`~...`), with no host. each item inherits `match`'s host, suffix and port scope.
- a deny entry takes a request when `match` matches and no `except` item spares it. a spared request continues to remaining deny entries, then allow entries, then the default.
- an allow entry admits a request when `match` matches and no `except` item withholds it. a withheld request continues to remaining allow entries, and is refused (`reason: url-not-allowed`) if none admits it.
- an exception is scoped to its own entry and decides nothing by itself. merging task and harness lists over a sandbox's list cannot weaken a sandbox's deny, and an allow's `except` does not block a request admitted by another allow on the same host (such as a bare allow).

## matching rules

exceptions fail closed for the list they sit in, which is the opposite direction from their enclosing entry. path readings are those of `docs/egress.md`: the path as sent, resolved, and rewritten for `;` parameters, backslashes, slash/dot lookalikes and double percent-decoding, alone and combined.

### on a deny (`except` spares)

- **every reading**: an item spares a request only when every reading of its path -- and each reading's `path.Clean` form with trailing slashes stripped (skipping `path.Clean("")`) -- matches it. `/a/b/..` resolves to `/a/` and cleans to `/a`, so `/a/**` spares neither; use `/a**` to include the directory.
- **no rewrite waiver**: unlike an allow entry, a deny's `except` never waives a rewrite reading (waiving `;` would spare `/a;b/key` when an origin drops parameters to `/a/key`). a glob item containing `;`, `\`, `%` or a slash/dot lookalike is therefore a load error. a regexp item may name them (e.g. `[^/;]+`), and still must match every reading.
- **anchored and case-sensitive**: regexp items are wrapped as `^(?:...)$` so they cannot spare longer paths, and match case-sensitively unless `(?i)` is written.
- **query**: no wildcard crosses the `?` separator (`spelledQuery`). an item spelling `?` spares only matching queries; one without spares any query. a path holding a literal `?` (sent as `%3F`) is never spared.
- **method and non-text paths**: a method prefix spares only those methods (case-insensitive); omitted spares any method `match` takes. paths with invalid utf-8 or control characters are never spared.

### on an allow (`except` withholds)

- **any reading**: an item withholds a request when any reading of its path (including `path.Clean`) matches, alone or with `?query`, case-insensitively.
- **unanchored regexps**: regexp items compile as `(?i)<re>` and match anywhere in the path; globs match the whole path.
- **no character restrictions**: `;`, `\`, `%` and lookalikes are valid in globs and matched as written across every reading.
- **method**: a method prefix withholds only those methods.

## host stage

- a mapping is a url entry, so its host triggers tls termination (mitm) and requires the run CA.
- exceptions cannot open a host. under `default: deny`, a host with no allow entry is refused at `CONNECT`. a bare deny on a host refuses at `CONNECT` before any `except` is consulted. a bare allow on a host admits every path on it regardless of another allow's `except`.
- bound key endpoints (`key-proxy.md`) are merged as allow entries, so a deny covering a bound endpoint still wins unless spared by that deny's `except`.

## shape, validation and deduplication

- supported in sandbox and task `egress.allow`/`egress.deny` and in `pats egress run` policy files. harness entries in machine files remain plain lines.
- mapping entries accept only `match`, `except` and `when`. duplicate keys, unknown keys, `null`, empty strings, an empty `except` list, or a mapping containing only `match` are load errors (both yaml and json).
- entries with neither `except` nor `when` serialise as plain strings; entries with either serialise as mappings in yaml, json, the proxy wire policy and `metadata.json`.
- list merging across sandbox, task and harness deduplicates entries whose `match`, `when` and `except` (in order) are identical. two deny entries sharing `match` with different `except` lists both apply (a request must be spared by both); two such allow entries admit what either admits.
- when a custom proxy is named (`egress.image` or `PATS_LXD_PROXY_BIN`), an older proxy fails to parse a policy containing a mapping/`except` entry and refuses to start (failing closed).

## audit and cli

- audit lines are unchanged: a spared request records whichever entry later decided; a taken deny records `rule: <match>`; a withheld request not admitted by another allow records `rule: <match>` of the first non-admitting allow with `reason: url-not-allowed`.
- `pats egress check` prints each `spared rule=<match>  except=<item>` and `withheld rule=<match>  except=<item>` line in evaluation order before the verdict.

## limits

- one level only (no exceptions to an exception); express deeper exclusions with separate entries.
- no allow-outranks-deny or `!` negation lines, keeping "deny always wins" and order-independent list merging intact.
- go's linear-time re2 engine only (no lookahead).
