# sandbox drivers and seams

every sandbox driver (`docker`, `podman`, `lxd`, `bwrap`, `host`) shares one construction rule, one `Driver` /
`Sandbox` / `Session` interface, one set of process helpers and timings, and one lease-based cleanup model. optional
build tags (`nopodman`, `nobwrap`, `nohost`) can omit individual drivers (`build-tags.md`).

## construction rule

every driver is built from three inputs and keeps no backend state in package globals, reads no configuration from
environment variables, waits on no wall clock and runs no direct `exec.Command`:

- **`process`** (`src/sandbox/process.go`): per-pats-process state -- run token, owner stamp (`<host>/<uid>`),
  `clock`, `timings`, registry client (`reg`), host cache/home/snap paths, host lease (`hostLease`), egress subnet
  slot allocator, trust bundles and per-driver state (`lxdProcess`). production uses `defaultProcess`; tests create
  isolated `process` instances so two instances model two concurrent pats processes. `sandbox.Shutdown()` tears down
  all leases and deferred deletes across drivers.
- **`runner`**: executes a driver's cli via `Run(ctx, stdin, stdout, stderr, args...)` or
  `Start(stdin, stdout, stderr, args...) (proc, error)`. production `execRunner` wraps `os/exec` and pipes `*os.File`
  streams through `unfileR`/`unfileW` so snap-confined clis (`lxc`) never receive inherited host file descriptors.
- **`Options`**: caller configuration. `Options.WithEnv()` is the sole place reading `PATS_EGRESS_POOL`,
  `PATS_LXD_UPLINK`, `PATS_LXD_PROXY_BIN`, `CONTAINER_HOST` and `CONTAINER_CONNECTION`.

kept intentionally outside the three: host uid/gid/hostname, temp root (`MkTemp`), real-world ca validity clock,
`os.Executable`, and container `--cidfile` files.

`Open(o)` opens a production driver on `defaultProcess`; unexported constructors (`newLXD`, `newContainer`,
`newBwrap`, `newHost`) are used in tests.

## interfaces and registration

drivers register via `registerDriver` (`src/sandbox/drivers.go`) with a `driverDef` (`open`, `reopen`, `sweep`,
`purge`, `traits`). `Traits{Unboxed, NoImages, HostCLIs}` lets `internal/eval` branch on capability rather than
driver names.

```go
type Driver interface {
	Target(ctx context.Context) (Target, error) // pin key (docker:<ctx>, lxd:<remote>, bwrap:<host>), daemon id, version
	CPUs(ctx context.Context) int               // for -j auto; 0 when unknown

	Resolve(ctx context.Context, ref string) (Image, error) // ErrNoImage when absent
	Images(ctx context.Context) (map[string]bool, error)
	Pull(ctx context.Context, ref string, force bool, log io.Writer) (img Image, fetched bool, err error)
	Build(ctx context.Context, spec BuildSpec, log io.Writer) (img Image, base string, built bool, err error)
	ProxyImage(ctx context.Context, ref string, force bool, log io.Writer) (img Image, fetched bool, err error)
	Stamps(ctx context.Context, id string, clis []string) (map[string]string, error)
	RemoveImage(ctx context.Context, id string) error
	Upstream(ctx context.Context, ref string) (string, error)
	Arch(ctx context.Context, base string) (string, error)

	Sandbox(o SandboxOptions) (Sandbox, error)

	Runs(ctx context.Context) ([]RunRecord, error)
	Remove(ctx context.Context, r Resource) error
}
```

- **optional interfaces** (queried by type assertion): `ImageUsage` (lxd's `Usage(ctx, id)` for `last_used_at` /
  `uploaded_at`) and `TreeHost` (bwrap's `PlaceTrees`, `MissingTree`, `StampsOver` for harness cli trees).
- **`Sandbox` and `Session`:** `Sandbox` provides `Start` and `Run` (`PathsOf(sb, workdir, home)` returns
  `Paths{Work, Home, Prepare}`: real host paths for `host`, fixed in-sandbox constants for boxed drivers). `Session`
  provides `Push`, `Pull`, `Exec`, `HandOver`, `Sync` and `Close` (optional `NestedSession` adds `Nested`).
- **two option levels:** `Options` binds a driver to a place (`Driver`, `Remote`, `VM`, `Uplink`, `ProxyBin`,
  `ImageCache`, `EgressPool`, `ContainerHost`, `ContainerConnection`); `SandboxOptions` configures a sandbox on that
  place (image, proxy image, limits, profiles, config, nested, harness trees).
- **`internal/eval` holds policy only** (pins, staleness, ordering, reporting) and never invokes driver clis
  directly. pure helpers (`SandboxImage`, `ProxyImage`, `NormalizeRef`, `Repository`, `RegistryDigest`, `ContextHash`,
  `DockerfileFroms`, `MkTemp`) touch no daemon.

## shared helpers and timings

common cli driver patterns live on `process` and `runner`:

- **`combined(ctx, r, args)` / `output(ctx, r, args)`**: run to completion, returning trimmed combined output or
  stdout with stderr in the error.
- **`p.execCancellable(ctx, r, stdout, stderr, cancel, args)`**: runs `cancel` on a fresh context if `ctx` ends
  first (killing processes inside the sandbox), then sends `SIGTERM` and `SIGKILL` after `execGrace`. pre-start cancel
  returns `ErrLaunch`; a killed exec returns its exit status (`exitResult`) with no error; a process that exits 0
  after cancellation reports `ctx.Err()`.
- **`follow(r, stdout, args)`**: manages long-running stream processes whose stderr emits a `listening ` line
  (lxd proxy, container `logs -f` follower), with clock-bounded readiness and graceful stop.
- **egress material (`egress_material.go`)**: shared policy, per-run mitm ca, merged trust bundle, env generation,
  canary/reachability probes and audit folding.

driver waits and bounds live in `timings` (`defaultTimings`, shrunk in tests): `leaseEvery` (2m), `leaseWake` (30s),
`leaseStale` (10m), `instanceGone` (5m), `deleteRetry` (2s), `ready` (3m), `readyPoll` (1s), `onlineRetry` (2s),
`proxyReady` (15s), `execGrace` (10s), `followerGrace` (2s), `cliCleanup` (30s), `proxyFetch` (5m), `stamp` (2m),
`childReady` (15s), `lxdBackoff` (`[2s, 5s]`), `launchCleanup` (1m). retry waits use `clock`; context deadlines use
wall time. low-level process-group kill plumbing (`GroupWaitDelay` in `group.go` and `execRunner.waitDelay` in
`process.go`) stays separate from `timings`.

## cross-driver tests

shared test utilities live in `src/sandbox/fake_test.go`: `runFunc`, `procRunner` (with ordered signal logs),
`callLog`, `testProcess`, `manualClock` and `faults`. state-tracking daemon fakes (`fakeServer` in `lxdfake_test.go`,
`fakeDaemon` in `dockerfake_test.go` / `dockerimages_test.go`) parse flags by name and fail on unknown argv.

cross-driver conformance tables run against every applicable driver:

- **`TestExecCancel`** (plus `TestExecCancelHost`): cancellation sequence, `ErrLaunch` on pre-cancelled context,
  killed exit status and clean-exit-after-cancel handling.
- **`TestSessionConformance`**: `Push`, `Pull`, `Exec` and idempotent `Close` across `lxd`, `docker`, `podman`,
  `bwrap` and `host` (container copy rules are also checked against real docker/podman).
- **`TestDriverConformance`**: `Pull`, `Resolve`, `Build`, `RemoveImage`, in-use refusal, `Images` and `Target`
  across `lxd`, `docker`, `podman` and `bwrap`.

per-driver fault sweeps (`lxd_server_test.go`, `container_daemon_test.go`) verify zero leaked run resources across
every call-level failure mode.

## unified lease-based clean

`Clean`, `CleanTemp` and `CleanHarness` (`src/sandbox/clean.go`) remove leftovers from dead runs across all drivers
under one liveness rule (holding `pats init`'s machine lock while acting):

- **stamps.** every run resource carries the run token and owner (`user.pats.run`/`user.pats.owner` on lxd;
  `pats.run`/`pats.owner` labels on docker/podman, including `pats-stamp-*` containers; token in temp-dir owner
  files).
- **leases.** each pats process renews its lease every `leaseEvery` (2m) via a loop waking every `leaseWake` (30s, so
  waking from sleep renews promptly); leases go stale after `leaseStale` (10m). lxd stores the lease on its server
  marker acl (`Held: true`, `lxd.md`); local/container/bwrap/host runs store `<host> <pid>` in `run-<token>.lease`
  beside the temp root before creating their first container or temp dir.
- **verdict (`judge`).**
  - for `Held` runs (lxd): if a local lease file exists on the current host and its pid is gone -> `dead`
    immediately (even if the server lease is fresh); a live local pid does not override a stale server lease.
    otherwise the server lease decides: stale -> `dead`; fresh -> `alive`; missing lease -> `alive` if any resource
    is younger than `leaseStale`, else `dead`. (`Held` runs are never `unknown`.)
  - for non-`Held` runs (local lease file):
    - unreadable lease file -> `unknown`.
    - readable lease file on the current host -> its pid decides regardless of mtime (live pid -> `alive`, protecting
      suspended or waking processes; dead pid -> `dead`).
    - readable lease file from another host -> stale mtime -> `dead`; fresh mtime -> `alive`.
    - missing lease file -> if `Owner` does not match this user/host (another user, host or `DOCKER_HOST`), `unknown`;
      if `Owner` matches, `alive` while any resource is younger than `leaseStale`, else `dead`.
- **removal order.** `sandbox` -> `network` / `acl` -> `alias` -> `image` -> `marker` / lease record last. any failed
  removal keeps the record so the next clean retries.
- **run-private lxd aliases (`pats-img-<key>-<token>`).** if the image has another alias, only the private alias is
  removed; if it is the sole alias, image and alias are removed only once unused for 30 days (`last_used_at` /
  `uploaded_at`).
- **flags:**
  - `--run <token>`: removes that run regardless of lease.
  - `--all`: removes `unknown` runs (explaining why), unused shared resources (lxd `patsup`), and pats-owned images
    (docker/podman images tagged `pats-build:<hash>`, safe `pats.context-hash` labels excluding derived user twins,
    pats registry pulls and pinned images from registered projects, keeping layer parents of kept images and in-use
    images unless forced; lxd `pats` project images; removed in passes). live runs with readable fresh leases stay
    protected.
  - `--force`: implies `--all` plus live runs, containers holding images being removed, and all temp dirs and lease
    files.
- **events.** clean emits `CleanEvent` records (`action`: `remove | keep | leave | skip | warn`; `kind`: `sandbox`,
  `network`, `acl`, `alias`, `image`, `marker`, `temp`, `lease`, `ident`, `owner`, `artefact`, `tree`, `live`,
  `unknown`, `legacy`; `StaleIn` for live runs) for human, `--json` and dry-run output.
- **`CleanTemp` and `CleanHarness`.** `CleanTemp` sweeps dead temp dirs, the docker snap cli root if present, legacy
  cache dirs (preserving `client-id` with a `legacy` event), driver `sweep` hooks (bwrap `.new`/`.dl`), orphan stale
  lease files (skipped if any driver failed to list) and orphan identity files. `CleanHarness` removes fetched
  harness artefacts (skipping `fetch-*` newer than `fetchGrace`, 1h) and runs driver `purge` hooks (bwrap harness
  trees).
