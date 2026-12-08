# system tests with spread

pats runs end-to-end system tests via spread (`github.com/canonical/spread`), configured in `spread.yaml` with backend
scripts in `hack/spread/` and tasks in `tests/spread/`. spread exercises pats as a user runs it -- cli lifecycle from
`init` to `clean`, snap plugs, engine installations, and host firewalls -- on disposable systems.

## backends

both backends are adhoc: an allocate script provisions a system and reports its ssh address, and a discard script
tears it down.

### bread: native pats on docker

each system is a `ghcr.io/lczyk/spread-bread/bread:<ver>` container (ubuntu + sshd) for `ubuntu-24.04` and
`ubuntu-26.04` on `amd64` and `arm64`, driving the host's docker through `/var/run/docker.sock`.

- **binaries:** `make spread` compiles static linux binaries into `.spread/pats-linux-<arch>`. `bread_allocate.sh`
  copies the binary to `/usr/local/bin/pats` and copies `docker` and `docker-buildx` from a digest-pinned
  `docker:28.5.1-cli` image (bread ships neither, and pats builds with buildkit).
- **matching bind paths:** sandboxes started by pats run as siblings on the host daemon, which resolves bind mounts
  against the host. allocate bind-mounts `$PATS_SPREAD_SHARED/<name>` (default `${TMPDIR:-/tmp}/pats-spread/<name>`,
  which docker desktop shares with its vm) at the identical path inside the container and writes it to
  `/etc/pats-spread-dir`; the suite sets `HOME` and projects there.
- **isolation and teardown:** the container's hostname equals its name, heading `pats.owner` (`<host>/<uid>/<client>`)
  so parallel workers on one daemon never clean each other's runs. `bread_discard.sh` runs `pats clean` inside, sweeps
  any leftover containers and networks matching `<name>/`, deletes the shared dir from inside (files are root-owned on
  linux), and removes the container. failed allocations undo themselves via `trap` in allocate.
- **ssh address:** bridge ip on linux, published `127.0.0.1` port on macos (`BREAD_NET=bridge|publish` overrides).
- **limits:** no systemd or snapd, and sandboxes share the host network; snap, lxd, and firewall tests run on `lxd`.

### lxd: the snap and nested engines

each system is an ubuntu system container (`ubuntu-22.04`, `ubuntu-24.04` with 2 workers, `ubuntu-26.04` with 2
workers) on the local lxd, host arch only, configured with `security.nesting=true` and `mknod` / `setxattr` syscall
intercepts so docker and lxd run nested inside.

- **setup:** `lxd_allocate.sh` pushes `.spread/pats_<arch>.snap` to `/var/tmp/pats.snap` and
  `.spread/pats-linux-<arch>` to `/usr/local/bin/pats`, enables root password ssh for spread, and stamps
  `user.spread.address` for discard. suite `prepare` installs the snap and creates user `tester`; tasks install
  engines via `tests/spread/bin/engine` (adding `tester` to the engine group) and run pats via `as-tester`.
- **reset between tasks:** `restore-each` runs `tests/spread/bin/reset-system`, which purges `docker`/`lxd` snaps and
  `ufw`, stops apt docker and clears its state (leaving the apt package installed, since purging and reinstalling it
  loses its socket unit), flushes nftables, deletes bridges, turns `net.ipv4.ip_forward` off, and wipes `/home/tester`.
  docker 28+ sets a `FORWARD` drop policy only when it enables forwarding itself, so the docker firewall task turns
  forwarding off before starting docker.
- **limit:** local lxd only; containers on a remote lxd sit on that server's bridge, out of reach of the spread host.

## suites

`tests/spread/bin/` is on `PATH` for both suites. `pair <engine>` runs `tests/spread/project/` with a stub agent under
docker, steps in a step sandbox of `<engine>`, an image with a placed harness cli (`pi`), scoring, and `pats clean -n`.

- **`tests/spread/bread/`:** `pair` (docker pair) and `kill-clean` (hard-killing pats mid-pair leaves a sibling
  sandbox that `pats clean` removes).
- **`tests/spread/snap/`:**
  - `basics` (all releases): build tags, static binary (`readelf -l` has no `INTERP`), version stamp, and reduced-build
    load errors for host driver and host steps.
  - `docker` (`24.04`, `26.04`): `apt` (`pats:docker`), `snap` (`pats:docker docker:docker-daemon`), and `native`
    (non-snap `/usr/local/bin/pats` against the docker snap, `docs/spec/docker-snap-paths.md`).
  - `lxd` (`24.04`, `26.04`): `lts` (`5.21/stable`) and `latest` (`latest/stable`), running a pair behind an egress
    policy.
  - `firewall` (`24.04`, `26.04`): `ufw` and `docker`, verifying an lxd pair fails with pats's hint and passes once
    the printed rules for `patsbr+` and `patsup` are applied.

## running and ci

- `make spread` runs `bread` on the host arch (`24.04` and `26.04`); narrow with `SYSTEMS=..` (e.g.
  `bread:ubuntu-26.04-arm64`, `lxd:`) and pass spread flags via `ARGS=..` (`-v`, `-reuse`, `-debug`).
- `make spread-smoke` runs `SPREAD_SMOKE` (`tests/spread/snap/basics` plus `lxd:ubuntu-26.04:tests/spread/snap/docker`
  `apt` and `snap`), requiring a local lxd and `.spread/pats_<arch>.snap`.
- `lint_and_test.yml`'s `spread-bread` job runs `make spread ARGS=-v` on `ubuntu-24.04` and `ubuntu-24.04-arm`.
- `snap.yml`'s `spread-snap` job runs `make spread-smoke` on pull requests and `main` pushes (omitting ~8m nested lxd
  pairs, which `lxd-e2e` covers per change), and runs the full suite (one runner per release via
  `SYSTEMS=lxd:ubuntu-<ver>`) on `v*` tags, pull requests changing `VERSION`, weekly, and by hand. `publish` waits on
  it.
- because spread hides passing task output, the snap suite logs step times with `tests/spread/bin/stamp` to
  `/var/tmp/spread-stamps`, `lxd_discard.sh` pulls them into `.spread/stamps/`, and ci prints them.

## current gaps

- no privileged bread backend for bwrap and podman yet.
- no lxd vm backend yet (system containers only).
