# pats as a snap

pats is packaged as a strictly confined `core24` snap (`snap/snapcraft.yaml`) for `amd64` and `arm64`, built on the
build-tag seams (`docs/spec/build-tags.md`) and step sandboxes (`docs/spec/step-sandbox.md`). strict confinement
installs without `--classic` and runs under apparmor with only the access its plugs grant.

## capabilities and limits

the strict snap supports:

- **drivers:** docker (apt docker or the docker snap) and local lxd (the lxd snap), driven through clients shipped
  inside the snap.
- **steps:** step sandboxes only (`step-sandbox`).

what it excludes or cannot do (use a native build for these):

- **host driver and host steps (`nohost`):** a strict snap cannot run host tools. configs naming a host sandbox or a
  host step without a `step-sandbox` fail at load.
- **bwrap (`nobwrap`):** requires user namespaces (`userns` is super-privileged in snapd's base declaration) and a
  bundled bwrap binary.
- **podman (`nopodman`):** cannot execute host podman, and a bundled `podman-remote` would need the `podman` plug
  (`deny-connection: true`) plus the user's socket service.
- **lxd remotes:** user remote configs live under `~/snap/lxd/common/config`, which `home` cannot read. local lxd
  only.
- **host docker config:** the shipped docker cli reads `DOCKER_CONFIG=$SNAP_USER_COMMON/docker`, not `~/.docker`.
  private registries pulled or built through `docker` require `pats.docker login <registry>` (the snap exposes a
  `docker` app sharing that `DOCKER_CONFIG`). pats's own oras registry requests remain anonymous
  (`src/sandbox/registry.go`), as in a native build.
- **no `no-new-privileges` on the docker snap:** the docker snap's daemon runs under apparmor profile
  `snap.docker.dockerd`, and containers started with `--security-opt no-new-privileges` cannot transition to
  `docker-default`, causing every exec to fail. pats probes `DockerRootDir` once and omits the flag under
  `/var/snap/docker/` (`src/sandbox/engines.go`), in both snap and native builds; an agent running as root there could
  gain privileges through a setuid binary in its image.
- **platforms:** linux classic only. there is no snap on macos, and on ubuntu core the `docker` plug cannot connect
  (`on-classic: false`).

## build and shipped clients

- **pats binary:** built statically (`CGO_ENABLED=0`, `-trimpath`, no upx) via
  `go install -tags=nohost,nobwrap,nopodman ./...` in `override-build` rather than the go plugin's default build
  (which runs `go mod download all`, modifying `go.sum` and stamping a clean checkout dirty). static linking is
  required because lxd pushes `os.Executable()` into its proxy instance (`src/sandbox/lxd_egress.go`).
- **version and grade:** a clean tree whose `HEAD` is tag `v$VERSION` builds with `-buildvcs=false` and version
  `$VERSION` (matching the release's lxd proxy image key in `src/sandbox/images.go`); any other tree keeps vcs info
  and gets version `$VERSION+git<sha7>`. versions with a `-` suffix get `grade: devel`, otherwise `stable`.
- **shipped clients** (pinned in `snap/snapcraft.yaml`, bumped manually):
  - `lxc`: static go build from a pinned `canonical/lxd` tag (`lxd-6.10.1`) with `source-subdir: lxc` so only the
    client is compiled.
  - `docker` and `docker-buildx`: downloaded from pinned upstream static releases (`28.5.1` and `0.29.1`) and verified
    against per-arch sha256 sums in `override-pull`. `docker` and `lxc` land in `$SNAP/bin` (first on `PATH`);
    `docker-buildx` sits in `$SNAP/lib/docker/cli-plugins/` and the `bin/docker-plugins` command-chain script symlinks
    it into `$DOCKER_CONFIG/cli-plugins` on each launch so `docker build` uses buildkit instead of the deprecated
    legacy builder.

## plugs

- **`network`, `network-bind`, `home`:** auto-connected (on classic distros for `home`).
- **`docker`:** manual until store auto-connect is granted -- `snap connect pats:docker` for apt docker
  (`/run/docker.sock`) or `snap connect pats:docker docker:docker-daemon` for the docker snap.
- **`lxd`:** manual until store auto-connect is granted -- `snap connect pats:lxd lxd:lxd`. the snap sets
  `LXD_DIR=/var/snap/lxd/common/lxd`.

the user must still belong to the `docker` or `lxd` group. an unconnected plug fails at the first engine call with a
socket permission error.

## paths and environment

- **state:** `XDG_CACHE_HOME` is `$SNAP_USER_COMMON/cache` (cache at `~/snap/pats/common/cache/pats`,
  `docs/spec/cache-dir.md`) and `XDG_CONFIG_HOME` is `$SNAP_USER_COMMON/config` (machine file at
  `~/snap/pats/common/config/pats/machine.yaml`, `docs/spec/machine-file.md`). keeping both under `$SNAP_USER_COMMON`
  preserves them across refreshes without copying. the docker snap's daemon can bind-mount paths under
  `~/snap/pats/common`.
- **projects:** must sit under `$SNAP_REAL_HOME`, owned by the running user, and outside top-level hidden directories
  (`~/.work`), `~/bin` (read-only under `home`), `~/snap` (other snaps' data), `/tmp` (snap-private), and paths
  outside `$HOME` (`/srv`, `/opt`). hidden subdirectories inside a project (such as `.pats/runs`) are reachable.
- **environment:** `HOME` is `~/snap/pats/<rev>`, so pats uses `$SNAP_REAL_HOME` whenever it refers to the user's real
  home (keyless logins, step-sandbox tree guard, docker snap visibility). `XDG_RUNTIME_DIR` and `/tmp` are
  snap-private. `SNAP_*` variables reach the shipped clients and are never forwarded into sandboxes.

## keyless harnesses

default login files (`~/.claude/.credentials.json`, `~/.codex/auth.json`) live in hidden top-level directories that
`home` denies (symlinks to them also fail apparmor checks).

- `PATS_<CLI>_AUTH_PATH` (`PATS_CLAUDE_AUTH_PATH`, `PATS_CODEX_AUTH_PATH`, available in every build) points to a
  readable copy under a `home`-reachable path (e.g. `~/pats-auth/codex.json`, mode `0600`). when set, a missing or
  unreadable path fails preflight immediately naming the variable rather than falling back (`internal/agent/agent.go`).
- when unset and the default path is unreadable (strict snap) with no token variable set, preflight fails naming the
  variable.
- for `claude-cli-keyless`, `CLAUDE_CODE_OAUTH_TOKEN` (from `claude setup-token`) is forwarded via `auth-env`,
  requires no file, and suppresses the unreadable-default error (`internal/eval/harness.go`). copied login files go
  stale if the host cli rotates its refresh token.

## host ca store, clean, and refreshes

- **ca store:** core24 exposes the host's `/etc/ssl/certs`, so pats's own tls connections (such as oras registry
  calls) trust host-installed ca certificates automatically. sandboxes and egress proxies run in their own containers
  or instances and use their image roots plus machine-proxy trust (`src/sandbox/machineproxy.go`).
- **`pats clean` across installs:** a snap install and a native install have separate caches and client ids. under
  docker, each treats the other's containers as foreign (`pats clean --all` removes them). under lxd, both read the
  server-side lease first, so either cleans the other's dead runs and leaves fresh ones alone.
- **refreshes:** snapd's refresh app awareness holds refreshes while `pats` runs (up to snapd's limit) when cgroup
  tracking succeeds; ci runners can pin with `snap refresh --hold pats`. a running process retains its
  `/snap/pats/<rev>` mount while that revision is kept (`refresh.retain`), and `$SNAP_USER_COMMON` is shared across
  revisions.

## distribution and ci

`.github/workflows/snap.yml` builds and publishes the `pats` snap on track `latest`:

- **channels:** pushes to `main` publish to `edge` (`VERSION+git<sha7>`); `v*` tags (pre-releases and releases alike)
  publish to `beta`. `candidate` and `stable` are promoted manually.
- **testing:** `spread-snap` runs spread's smoke suite on pull requests and `main` pushes, and the full suite across
  ubuntu 22.04, 24.04, and 26.04 on `v*` tags, pull requests changing `VERSION`, weekly schedules, and manual
  dispatches (`docs/spec/spread.md`).
- **publishing:** one `publish` job per channel runs at a time, checks that a beta tag equals `v$VERSION`, waits until
  `sandbox:v$VERSION` and `egress-proxy:v$VERSION` exist in ghcr (every snap pins the images of its `VERSION`),
  verifies no newer non-markdown commit is on `main` (edge) or newer `v*` tag sits on a descendant (beta), and
  releases `amd64` then `arm64` using `SNAPCRAFT_STORE_CREDENTIALS`. an arch failure after the first arch succeeds
  leaves the channel split until the latest run is re-run.

## current gaps

- no `pats.lxc` app for managing lxd remotes.
- no podman support.
- no shell completions.
