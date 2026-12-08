# the bwrap driver

## purpose and limits

the bwrap driver runs each sandbox with [bubblewrap](https://github.com/containers/bubblewrap): unprivileged linux
namespaces over an unpacked registry image, started by the invoking user with no daemon and no root at run time.
the agent sees the image rather than the host, and egress is enforced through pats's proxy on a network namespace
with no route out.

bwrap is not for tasks that need nested containers or vms (docker, lxd, or spread inside the sandbox): it gives the
agent one uid, no capabilities and `no_new_privs`. use the lxd driver (`nested.md`) or the host driver
(`host-driver.md`) for those.

limits:

- **one uid.** an unprivileged user namespace maps only the invoking user. every file in the rootfs belongs to the
  current exec's uid (uid 0 during `prepare`, host uid during the agent run). the agent can modify image files inside
  its own overlay (never the stored rootfs), `chown` to another id fails, and package installs that chown to a system
  user fail.
- **no setuid or sudo.** bwrap sets `no_new_privs`, so `sudo` and setuid binaries fail; `sudo: true` is a load error.
- **shared host kernel.** namespaces share the host kernel like a rootless container; a vm is the stronger boundary.
- **nothing outlives an exec.** each exec runs its own `bwrap` process and pid namespace, so background daemons
  started by `prepare` exit when `prepare` ends.
- **no resource limits** (`limits:` is refused) and **anonymous registry pulls only** (no private registry auth).
- **layer compression.** gzip, zstd (via `klauspost/compress`, capped at a 128 MiB window) and uncompressed tar.
- **proxy lifetime.** the proxy runs as a host child of pats; on linux the kernel ends it if pats dies.
- **build tag.** building with `-tags nobwrap` omits the driver (`build-tags.md`).

## platform and preflight

linux only. requires `bwrap` 0.10 or later on `PATH` (for `--overlay`), unprivileged user namespaces allowed for
`bwrap`, and unprivileged overlayfs (linux 5.11+).

preflight runs `bwrap --version`; a missing or older binary fails start with the version found and the version
needed. user-namespace and overlayfs errors surface from `bwrap` on the first exec with the sandbox name attached.
on non-linux hosts, `pats.yaml` still loads so one config can serve macos and linux; starting a selected bwrap pair
fails.

checked environments (ubuntu cloud images on lxd, archive bubblewrap):

| host environment | bwrap behaviour |
|---|---|
| ubuntu 26.04 vm (bwrap 0.11.1) | works out of the box (`bwrap-userns-restrict` apparmor profile permits userns) |
| ubuntu 24.04 vm (bwrap 0.9.0) | fails: no `--overlay`, and apparmor blocks userns unless relaxed |
| lxd container (26.04 in 26.04 vm) | works with `security.nesting=true`; without it, mounting a fresh `/proc` fails |
| lxd container (24.04) | userns works with nesting, but bwrap 0.9.0 lacks `--overlay` |
| docker container | requires seccomp, apparmor and systempaths unconfined plus cache on a volume (overlayfs rejects upper/lower on the container's own overlay root even under `--privileged`) |

## configuration

```yaml
sandboxes:
  kind: sandbox
  items:
    light:
      driver: bwrap
      image: ghcr.io/lczyk/pats/sandbox:26.04   # optional; defaults to the published pats sandbox image
      egress:
        allow:
          - .ubuntu.com
```

- allowed keys: `image`, `egress` (a mapping or `none`), `key-proxy` (with an egress mapping), `env`, `max-parallel`.
  `prepare` runs as root inside the namespace.
- refused at load (each named): `build`, `base`, `provision`, `limits`, `sudo` (sandbox or task), `vm`, `remote`,
  `profiles`, `config`, `egress.image`, `nested`, `sand-not-boxed`.

## image store and harness trees

`pats init` resolves the registry ref to a digest via `oras-go` (`registry.go`, verifying manifest and blob digests
and sizes) and records the pin under target `bwrap:<hostname>`. files live under `<cache>/bwrap/`:

- **`rootfs/<key>/`** (`<key>` is the digest with `:` replaced by `-`): layers unpacked in order as the invoking
  user, applying whiteouts and opaque dirs, skipping device nodes (bwrap provides `/dev`), stripping setuid/setgid
  bits and dropping ownership. every write goes through `os.Root` rooted at the unpack dir so `..` paths, absolute
  link targets and writes traversing symlinks outside the rootfs are refused.
- **`rootfs/<key>.env.json`**: image config `Env`, replayed on exec so image `PATH` and defaults hold.
- **`rootfs/<key>.json`**: cached `stampScript` output for the bare rootfs.
- **`rootfs/<key>.lock`**: `flock` coordination. unpack writes into `rootfs/<key>.new` (downloading blobs under
  `rootfs/<key>.dl`) while holding an exclusive lock and renames on completion; concurrent pulls wait and reuse the
  result. running sessions hold a shared lock; `RemoveImage` takes a non-blocking exclusive lock and refuses images
  in use. `CleanTemp` removes `.new` and `.dl` dirs only when it acquires the non-blocking exclusive lock, so active
  unpacks are never touched.
- **`refs/<sha256(normalised-ref)>`**: maps normalised image refs to their stored digest.
- **`harness/<tree-id>/`** and `.lock`: harness cli trees (`TreeHost` interface, `harness-images.md`). a session
  stacks the pin's trees over the rootfs using extra `--overlay-src` flags (rootfs first, trees lowest first), locked
  the same way as the rootfs. `StampsOver` runs `stampScript` over a throwaway session with those trees (stored in
  the pin, not beside the rootfs). `CleanHarness` (`pats clean --all`) purges unused harness trees.
- **`pats-<version>-<arch>`**: static linux forwarder binary fetched during `pats init` when the running `pats`
  binary is dynamically linked.

on `Driver` (`sandbox-seams.md`): `Resolve`, `Images`, `Pull`, `Stamps`, `RemoveImage`, `Upstream` (`RegistryDigest`)
and `TreeHost` (`PlaceTrees`, `MissingTree`, `StampsOver`) are supported. `Build` is unsupported; `Runs` lists
nothing (no daemon state outlives pats); `ProxyImage` ensures the forwarder binary is present (no proxy image is
pinned).

## sessions

- **start** acquires the process lease, takes shared locks on the rootfs and any harness trees, creates `upper/`,
  `work/` and `egress/` under a cache temp dir, and starts the egress proxy when a policy is configured.
- **exec** runs one `bwrap` process per call over the same lower dir(s) and `upper`/`work` dirs so later execs see
  earlier writes. execs on a session are serialised because overlayfs forbids concurrent mounts sharing an upper dir.
  - namespaces: user, mount, pid, ipc, uts, plus net unless open; `--die-with-parent` and `--new-session`.
  - filesystem: `--overlay-src <rootfs>` (plus any harness trees) `--overlay upper work /`, fresh `/proc`, minimal
    `/dev`, no `/sys`; workdir bound read-write at `/workspace`, spec mounts bound as requested, mount masks applied
    with `--tmpfs`.
  - identity: `Root` runs with `--uid 0 --gid 0 --cap-add ALL`; the agent runs as host uid and gid with no
    capabilities.
  - env: `--clearenv`, then image `Env` overlaid with pats's env is fed on stdin via `envScript` / `envArgv` so
    secrets never appear in bwrap's argv.
  - `prepare` sets `APT_CONFIG` to a pushed file with `APT::Sandbox::User "root"` because `_apt` does not exist in
    the single-uid namespace.
  - cancel: killing bwrap (pid 1 of the pid namespace) ends every process inside. pre-start cancel returns
    `ErrLaunch`; a bwrap that finished as the context ended keeps its result; a killed bwrap returns exit -1 with no
    error, unless it exited 0 despite being signalled, in which case it returns exit -1 with `ctx.Err()`.
- **push** runs a root exec that binds the host source read-only at a staging path and copies it into the overlay
  with `cp -a`, so `prepare` can remove its material afterwards.
- **pull** copies from the host side of a matching bind mount; paths outside binds return an error.
- **handover** and **sync** are no-ops (single uid, writable paths are host binds).
- **close** kills any active exec, stops the proxy, releases locks, makes the session dir writable (the kernel leaves
  overlay `work/work` mode 000) and removes it. safe to call twice.

## egress

- **policy (`egress:` mapping).** the sandbox runs in an isolated net namespace (loopback only, no route, no
  resolver). pats starts `pats egress run --listen unix:<session>/egress/proxy.sock` as a host child and waits for
  its `listening` line. `egress/` is bound into the sandbox at `/run/pats-egress`, and each exec wraps its command
  under `pats egress forward` (the static linux `pats` binary bound read-only: self if static, else
  `<cache>/bwrap/pats-<version>-<arch>`). the forwarder listens on `127.0.0.1:8080`, relays connections to the unix
  socket, runs the command as its child and exits with its status. the agent receives `HTTP(S)_PROXY=http://127.0.0.1:8080`,
  `/sbx-ca/bundle.pem`, the trust env and the policy merged with harness hosts. a missing forwarder binary fails
  start with an instruction to run `pats init` (runs never fetch). the agent can kill the forwarder (same pid
  namespace and uid), which only cuts off its own egress. fail-closed by construction; self-test still runs
  `probeCanary` (with proxy env cleared) and `probeReach` to `127.0.0.1:8080`.
- **`egress: none`.** isolated net namespace with nothing in it.
- **open (no `egress`).** shares the host network namespace and copies the host's `/etc/resolv.conf` into
  `upper/etc/resolv.conf`. services on the host's `127.0.0.1` are reachable unless a policy is set. behind a machine
  proxy (`chained-egress.md`), open sandboxes also receive the upstream proxy env and trust bundle and run
  reachability/online self-tests.
- **chained egress** (`chained-egress.md`). works unchanged, including loopback upstreams, because the proxy runs on
  the host.

## records and clean

- `metadata.json` records `driver: "bwrap"` and `egress.enforced: true`.
- `pats clean` removes dead session dirs (making them writable first) and crashed `.new`/`.dl` unpack dirs. `pats
  init` prunes unpinned rootfs entries that are not in use; `pats clean --all` purges unused harness trees.
