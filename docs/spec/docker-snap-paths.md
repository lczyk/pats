# docker snap paths

when a non-snap pats binary drives the docker snap (`/snap/bin/docker`), paths opened directly by the docker cli must
sit where the docker snap's confinement allows it to read and write them (`src/sandbox/cliroot.go`).

## why the cli and daemon differ

the docker snap confines both its cli and its daemon, with different filesystem visibility:

- **the cli** runs with a snap-private `/tmp` and the `home` plug: it can open user-owned files under `$HOME`, but
  cannot reach hidden top-level entries (`~/.cache`, `~/.work`), other snaps' data (`~/snap/<name>`), paths outside
  `$HOME` (`/srv`), or root-owned files. hidden subdirectories inside a non-hidden directory (such as `~/proj/.build`)
  are allowed.
- **the daemon** sees all of `$HOME`, hidden top-level entries included, so bind mounts from `~/.cache/pats/tmp` work.
  bind mounts under `/tmp` mount an empty directory and paths outside `$HOME` are refused.

bind mounts are resolved by the daemon and stay in `<cache>/tmp`. files opened by the cli itself (`--cidfile`,
`--iidfile`, `-f` dockerfiles, `--build-context`, `docker cp` sources) fail under `/tmp` or `~/.cache`.

the pats snap (`docs/spec/snap.md`) is unaffected because it ships its own docker cli (`snap/snapcraft.yaml`), which
talks to the docker snap's daemon over the socket rather than executing `/snap/bin/docker`.

## the cli root

`sandbox.MkTempFor(driver, prefix)` (`src/sandbox/cliroot.go`) allocates directories the docker cli opens itself:

- when `driver == "docker"` and `DockerSnapCLI()` is true, it creates the directory under
  `~/snap/docker/common/pats-tmp/<client-id>` (mode `0700`, resolved under `$SNAP_REAL_HOME` when set).
- otherwise (apt docker, docker desktop, podman, lxd, bwrap, host, or the pats snap), it delegates to `MkTemp`
  (`<cache>/tmp`).

placing these directories under `~/snap/docker/common` (`$SNAP_USER_COMMON` of the docker snap) makes them readable
and writable by both the docker snap cli and an unconfined pats, without moving other drivers' workdirs into docker
snap data (which `snap remove docker` deletes) or adding a visible directory at the top of `$HOME`. keying by
`<client-id>` (`src/sandbox/clientid.go`) isolates runs with different `XDG_CACHE_HOME` caches so neither cache's
`pats clean` mistakes the other's live directories for dead ones.

six call sites use `MkTempFor`:

- container cidfile (`pats-cid-` in `src/sandbox/sandbox.go`)
- image iidfile (`pats-iid-` in `src/sandbox/build.go`)
- generated `base:` / `provision:` dockerfile (`pats-build-` in `src/sandbox/container_driver.go`)
- placed harness cli build context (`pats-harness-` in `src/sandbox/container_driver.go`)
- `provision` and `prepare` material (`pats-material-` in `internal/eval/prepare.go`)
- step-sandbox script staging (`pats-steps-` in `internal/eval/stepbox.go`)

bind-mount sources stay in `MkTemp`. each cli-root directory carries a sibling `<dir>.owner` file and is deleted via
`RemoveTemp`, which also removes `<client-id>` once empty.

when pats first creates a directory in the cli root, it leaves a `<cache>/tmp/docker-snap` symlink pointing to
`~/snap/docker/common/pats-tmp/<client-id>` so someone inspecting `<cache>/tmp` can find the remaining directories.
pats always passes the real path to `docker`, never the symlink (the cli cannot traverse `~/.cache`), and `pats clean`
sweeps directories only, leaving the symlink intact.

## detection

`DockerSnapCLI()` checks `docker` on `PATH` once per process (`snapCLI` in `src/sandbox/cliroot.go`), following up to
8 symlinks. it returns true if any path in the chain sits in `/snap/bin` or links directly to `/usr/bin/snap`
(stopping at `/usr/bin/snap` without resolving it, as distros may symlink `/usr/bin/snap` to `/usr/lib/snapd/snapd`).

this check is separate from the daemon confinement probe (`confined` in `src/sandbox/engines.go`), which asks the
daemon for `DockerRootDir`: the pats snap's cli can drive the docker snap's daemon, and the docker snap's cli can
drive a remote `DOCKER_HOST`.

## cleanup and project build contexts

- **`pats clean` (`src/sandbox/clean.go`):** sweeps `~/snap/docker/common/pats-tmp/<client-id>` whenever it exists,
  even if the docker snap is no longer on `PATH`, using the same `--older-than`, `-a`, and `-f` rules as `<cache>/tmp`.
  both roots are scanned before sweeping leases so a lease is kept while any temp dir names it. clean never creates
  the directory, removes `<client-id>` once empty, and ignores permission errors silently (a strict pats snap cannot
  read `~/snap/docker`).
- **`build:` contexts (`dockerSnapReach` in `internal/eval/build.go`):** pats passes a project's `build:` context to
  `docker` in place without copying it. when `driver == "docker"` and `DockerSnapCLI()` is true, `pats init` rejects a
  resolved context that lies outside `$HOME`, inside a hidden top-level directory of `$HOME`, or inside another snap's
  `~/snap/<name>`, naming the reason.
- **ownership:** files read by the docker snap cli must belong to the invoking user; pats never uses a sandbox-owned
  directory (workdir or bind mount) as a `docker cp` source or build context on docker.

## limits and ci

- a wrapper script around `/snap/bin/docker` (rather than a symlink) is not detected. setting `XDG_CACHE_HOME` to a
  non-hidden directory under `$HOME` works around it because all six paths, cidfiles included, then sit under that
  temp root.
- there is no separate configuration option for the cli root beyond `XDG_CACHE_HOME`.
- `.github/workflows/lint_and_test.yml` runs `make test` against the docker snap in the `docker-snap` job (with
  `TMPDIR` under `$HOME` for `t.TempDir()`), and spread's `snap/docker:native` variant (`docs/spec/spread.md`) tests a
  non-snap pats binary against the docker snap end to end.
