# transient lxd errors and delete safety

the lxd driver talks to its server through the `lxc` cli, often over a network link. transient link drops are
classified, retried at the safest single layer, cleaned up safely on failure, and surfaced in pair results as
`status: "infra"` rather than blaming the agent.

## classification and `ErrPlace`

`transientText` (`src/sandbox/lxd_retry.go`) matches case-folded network failure strings (`transientTexts`) emitted
by `lxc`: `connection reset by peer`, `broken pipe`, `connection refused`, `i/o timeout`, `no route to host`,
`tls handshake timeout`, `unexpected eof`, and `close 1006`. "not found", "already exists", "in use", quota and
permission errors are never transient.

evidence is strictly scoped to output that only `lxc` can produce:

- **non-exec `lxc` calls** (`query`, `init`, `delete`, network/acl calls): full error text.
- **pats's own tar execs (`Pull`, `push`)**: only the last stderr line starting with `Error: ` (`transientTarLine`).
  `tar:` lines may contain instance-chosen filenames and are ignored (tar escapes newlines, so filenames cannot forge
  a standalone `Error: ` line).
- **never classified:** `prepare`, handover scripts, harnesses and agent execs. their output belongs to what ran
  inside.

transient `lxc` failures wrap `sandbox.ErrPlace` inside `placeErr{cause, tries, final}`:

- `tries` tracks whether an inner layer already exhausted retries so outer layers do not multiply attempts.
- `final` marks failures an outer `Start` retry must not repeat (proxy image build failure, failed `removeForRetry`,
  doubtful-key reconcile failure).
- `lxdMissing(err)` requires `!errors.Is(err, ErrPlace) && notFound(err)` so a transient error is never treated as
  "not found".
- `ErrLaunch` remains distinct (a start or exec never ran, for any reason).

## retries by call kind

`retry` tries an operation up to `lxdTries` (3) times with `lxdBackoff` (`2s`, `5s`) on the process clock, stopping
immediately on context cancellation (joining `ctx.Err()` with `ErrPlace` if cancelled mid-backoff) and formatting
`... (<n> tries, transient)`. each failure is retried at one layer only:

- **reads and idempotent writes (`l.lxcIdem`, `l.query`).** retried directly up to `lxdTries`, chosen explicitly per
  call site.
- **`Pull` / `syncBind`.** `Pull` retains both exec and `readTar` errors and returns the exec error when transient
  (so a mid-stream reset is not masked by `readTar`). `syncBind` retries each pull into a fresh temp dir within
  `syncTimeout`. a `readTar` failure with a clean exec (refused path, full local disk) is not retried.
- **`push`.** retains `pushTries` only for remote tar exits 120/121 (after the remote tar has exited); a lost stream
  is never retried in place because the remote tar might still be writing. during `Start`, a transient `push`
  triggers a full `Start` retry on a fresh instance. short env scripts on exec similarly use `envTries` and are not
  `ErrPlace`.
- **server setup (`prepareServer` / `setupServer`).** guarded by a mutex and `ready bool` (not `sync.Once`) so a
  failed setup is retried by the next start, one caller at a time. creates by name accept "already exists" on retry
  (the project is shared; the marker carries this run's token). failed setups never delete the marker because
  another remote name for the same server may have adopted it; unused markers expire under `pats clean`.
- **`Start` create retry.** retries up to `lxdTries` (under the caller's `setupTimeout`) on a single-try, non-final
  `ErrPlace` (e.g. `lxc init`, device/rule/start calls, push). before each retry:
  - `removeForRetry` deletes the sandbox instance (and proxy `<name>-p` if present) via `deleteInstance` under
    `launchCleanup` (1m) and requires confirmation that both are gone; if removal gives up, `Start` fails
    immediately (`final`).
  - each try derives fresh bridge and acl names via `bridgeName(instance, try)` (`patsbr<8 hex>`, 14 chars, within
    linux's 15-char interface limit) so a delayed create from an earlier try cannot collide. the failed try's bridge
    and acl are deleted best-effort and queued for deferred deletion.
  - `createOwned` adopts an existing network/acl only when its `user.pats.run` matches this run's token; otherwise it
    returns `errNotOurs` and `disown` clears `s.bridge` so cleanup never deletes another run's bridge.
- **image builds and doubtful keys.** proxy image builds inside `Start` are shared and end in `lxc publish`, so a
  transient failure ends `Start` immediately (`final`). for any non-forced build that fails transiently:
  - the key `"<remote> <alias>"` is marked doubtful on `lxdProcess` (serialised per key via `lockKey`) and build
    cleanup leaves the run-private alias (`pats-img-<hash>-<token>`) intact.
  - the next build for that key waits out `builderName(alias)` operations (`instanceGone`), checks both the shared
    alias and the run-private alias (claiming the private one if present), and rebuilds only when both return
    `lxdMissing` and the old builder is confirmed deleted (`deleteGone`). any transient lookup or removal failure
    keeps the key doubtful and returns `ErrPlace`.
  - non-doubtful cache lookups (`lxd.image`, `importCached` -> `*aliasUnknown`) follow the same rule: only
    `lxdMissing` triggers a build, never a transient lookup error.
  - forced builds (`pats init --force`) do not set doubtful marks.
- **suite steps and agent exec.** `prepare`, handover scripts and the agent exec are never retried or classified as
  `ErrPlace`.

## delete diagnostics and deferred deletes

- `deleteInstance` takes the caller's context (`instanceGone` 5m in normal cleanup, `launchCleanup` 1m in start
  retry, `cliCleanup` 30s in shutdown) and records the last delete error, last operations query error, or blocking
  operation description in its timeout error so leaks show whether the server was unreachable or busy.
- any instance whose deletion gave up is appended to `lxdProcess`'s deferred delete list alongside its pair's bridge
  and acl (even when bridge/acl deletion failed as "in use"). `sandbox.Shutdown` retries deferred deletes in order
  (instances before bridges/acls) within `cliCleanup` before removing the run marker.

## preflight and logging

preflight has no retry loop of its own: its sandbox `Start` retries as above, and once the sandbox is up the harness
runs once. start attempts and retry backoffs log at info during preflight and at detail in pair logs.

## `infra` pair status

any pair whose error chain carries `ErrPlace` (from start, sync or a pats-owned `lxc` call in between) records
`status: "infra"` in `metadata.json` with its cause in `error`:

- agent outcomes (`timeout`, `budget`) take precedence over a subsequent transient sync error (which appends to
  `error`); run interrupts win over everything.
- reports mark `infra` as `I` (between `timeout` and `error`); multi-run reports, `pats list`, run closing tallies,
  dry-run duration estimates and the run loop's completed count (`back`) all exclude `infra` alongside `error`.

## limits

- the classifier is lxd-only (local container daemons do not share these link drops).
- agent execs are never retried, and a dropped `lxc exec` stream during the agent run cannot be distinguished from a
  non-zero agent exit because both surface as exit code plus harness stderr.
- there is no link health check or cross-pair circuit breaker: a sustained outage fails pairs as `infra`.
