# cache dir

pats stores all per-user machine state under a single root on every operating system.

## location and layout

`sandbox.CacheDir()` (`src/sandbox/cachedir.go`) resolves to `$XDG_CACHE_HOME/pats` when `XDG_CACHE_HOME` is set and
absolute, and `~/.cache/pats` otherwise. a relative `XDG_CACHE_HOME` is ignored, per the xdg specification. pats does
not use `os.UserCacheDir()` for the active root so macos and linux share one location (`~/.cache/pats`) rather than
splitting state across `~/Library/Caches/pats` and `~/.cache/pats`.

the cache root holds:

- `tmp/`: temporary directories (`TempRoot()`) and their sibling `<dir>.owner` files (`src/sandbox/tmp.go`).
- `run-<token>.lease` and `run-<token>.ident`: per-run host lease and identity files (`src/sandbox/lease.go`,
  `src/sandbox/ident.go`).
- `client-id` and `client-id.lock`: random 16-hex client id used in `pats.owner=<host>/<uid>/<client>` labels
  (`src/sandbox/clientid.go`).
- `projects` and `projects.lock`: init's projects registry and the machine lock (`internal/eval/remove.go`).
- `harness/` and `bwrap/`: fetched harness artefacts (`docs/spec/harness-images.md`) and bwrap store trees
  (`docs/spec/bwrap.md`).

keeping the cache under `$HOME` is required for bind mounts: docker desktop, podman machine, and the docker snap's
daemon share `$HOME` with their vm or mount namespace, whereas host `/tmp` is not visible to confined daemons. if
`XDG_CACHE_HOME` points outside `$HOME`, confined daemons hit the same mount-namespace limit. paths opened directly by
the docker snap's cli (which cannot see hidden top-level entries under `$HOME`) use a separate cli root
(`docs/spec/docker-snap-paths.md`).

## legacy cache root

`sandbox.LegacyCacheDir()` returns `os.UserCacheDir()/pats` when that call succeeds and resolves (after following
symlinks) to a different directory from `CacheDir()` -- for example `~/Library/Caches/pats` on macos when
`XDG_CACHE_HOME` does not point there. on linux (or on macos with `XDG_CACHE_HOME=~/Library/Caches`), both resolve to
the same path and there is no legacy root.

when a legacy root exists, pats reads from it to remain compatible with runs started by older binaries, and never
writes to it:

- **client id migration:** `loadClientID` (`src/sandbox/clientid.go`) takes `client-id.lock` in the active root; if
  the active root lacks a valid id and the legacy root has one, it writes the legacy id into the active root via a
  temp file and hard link before returning it. the owner label therefore stays stable across upgrades.
- **read-only clean lookup:** `pats clean` determines ownership via `knownOwner()` (`src/sandbox/cachedir.go`), which
  reads `client-id` from the active root and then the legacy root under a shared lock without creating or repairing
  either file. with no valid id in either root, runs are judged as foreign (unknown). runs and `pats init` continue to
  use `loadClientID`.
- **leases:** `leaseFound` and `readLease` (`src/sandbox/lease.go`) check the active root first, then the legacy root.
  when `pats clean` finishes removing a non-held run's resources, it removes the lease (and its identity file) from
  whichever root held it.
- **temp sweep:** `CleanTemp` (`src/sandbox/clean.go`) sweeps the legacy root alongside the active root under the same
  rules (`--older-than`, `-a`, `-f`), reporting full paths. it never deletes the legacy `client-id`, `client-id.lock`,
  or the legacy root itself because an older binary could still hold the lock or write to it. once only those files
  and an empty `tmp/` remain, `pats clean` prints:
  `left legacy cache dir <path>: it holds only an old client id; remove it once no older pats is installed`.

## limits

- **side-by-side binaries:** do not run an older pats binary's `pats clean` while a newer pats is running. the older
  binary looks only in the legacy root, finds no lease for the new run, and can judge a live run dead by age. live
  temp dirs and leases are never moved between roots because running sandboxes hold open paths and bind mounts.
- **relative `XDG_CACHE_HOME`:** older pats versions wrote the projects registry and machine lock under a relative
  `XDG_CACHE_HOME` (per working directory). `CacheDir()` ignores relative `XDG_CACHE_HOME` and uses `~/.cache/pats`
  instead, and registries under relative paths are not migrated. until `pats init` is re-run in each affected project
  to re-register it in `~/.cache/pats/projects`, superseded container image cleanup (`pats init` in another project)
  misses that project's pins and may remove shared images it still uses.
