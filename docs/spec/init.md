# image initialisation and pins

pats separates image preparation from evaluation into distinct stages:

```
pats init    # pull, build, place harness clis, stamp components, write .pats/images.json
pats run     # run agents using pinned images; never builds or pulls
pats score   # score finished runs (uses step sandbox pins when scorers use step-sandbox)
pats judge   # run agent scorers using pinned images
```

`pats run`, `pats score`, and `pats judge` never build or pull images. if a required image or pin is missing, they
stop and print the `pats init` command to run.

## `pats init`

```
pats init [-S <suite>] [-a <agent>] [-t <task>] [--sandbox <name>] [--driver <name>] [--force] [--image-cache <dir>]
```

- selects every sandbox referenced by the matched pairs, plus the sandboxes of any judges (`agent-scorers.md`) and
  step sandboxes (`step-sandbox.md`) used by matched tasks or scorers. with no filters, every sandbox used by the
  config's suites is initialised (sandboxes defined in `pats.yaml` but unused by any suite are skipped).
- `--sandbox` and `--driver` narrow which sandboxes within that selection are initialised (`cli-filters.md`).
  `--driver` does not switch a sandbox's configured driver; it selects sandboxes already using that driver.
- `--force` bypasses driver caches and rebuilds or re-pulls each selected sandbox from scratch.
- `--image-cache <dir>` imports missing lxd container images from a local directory by alias (`image-cache.md`, lxd
  containers only).
- build and pull output goes to `.pats/init/<sandbox>.log` (`-v` logs build steps; `-vv` streams build and pull
  output to stdout); on failure, the log path and error tail are printed.

what `pats init` does per driver:

- **docker, podman**:
  - `image:` -- resolves locally, or pulls if absent (`--force` re-pulls).
  - `build:` -- builds from `context` and `dockerfile` (`--force` skips the dry build cache and passes `--no-cache`).
  - `provision:` or `base:` -- pulls base if absent (defaulting to the pats sandbox image when `base:` is omitted),
    fetches and places the sandbox's harness clis (`harness-images.md`), and runs `provision` in a generated
    dockerfile.
  - default sandbox -- pulls `ghcr.io/lczyk/pats/sandbox:v<version>` on release versions (or `:latest` with a warning
    on non-release versions); `--force` re-pulls afresh; when the sandbox's harness set is non-empty, builds a layer
    on top to copy the cli trees in (`harness-images.md`).
  - egress proxy -- when `egress:` is set, pulls `ghcr.io/lczyk/pats/egress-proxy:v<version>` on release versions
    (or `:latest` with a warning on non-release versions, unless a custom proxy image is configured).
- **lxd**:
  - `image:` -- copies from another remote into the `pats` project when `image:` contains `:` (`--force` re-copies),
    or resolves an existing image on the server.
  - otherwise -- builds or reuses content-keyed images (`pats-img-<key>`) in layers: base layer (`ubuntu:26.04` +
    base tools + harness clis, or custom `base:` + harness clis when placing clis), then project `provision` on top.
    builds or reuses the proxy container image (`ubuntu-minimal:26.04` + pats binary) when `egress:` is set.
- **bwrap**: pulls the oci image for the host architecture into `<cache>/bwrap/rootfs/<manifest>/`, unpacks harness
  cli trees into `<cache>/bwrap/harness/<tree>/`, and when `egress:` is set fetches the static forwarder binary
  (`pats-<version>-<arch>`) from the proxy image into `<cache>/bwrap/` if pats itself is not a static linux binary
  for the host arch (`bwrap.md`). does not pin a proxy image because the proxy runs on the host.
- **host**: has no images; init logs and skips it.

`pats init` does not read `.pats/images.json` first to decide what to skip; reuse happens through each driver's own
cache unless `--force` is set:

- **docker, podman**: pulls skip when the ref already resolves locally; builds hash the dockerfile, context, and
  resolved `FROM` image ids and reuse an existing `pats-build:<hash>` image carrying the matching `pats.context-hash`
  label without running `build`.
- **lxd**: looks up the content-keyed alias `pats-img-<key>` on the server (or imports it from `--image-cache`) and
  reuses its fingerprint on a hit.
- **bwrap**: reuses unpacked rootfs directories, harness trees, and forwarder binaries already present in
  `<cache>/bwrap/`.

## pins (`.pats/images.json`)

`.pats/images.json` (format version `1`, local to the machine and git-ignored) maps each target and sandbox name to
the exact image ids pinned by `pats init`.

target keys:

- `docker:<context>` (plus `daemon` id from `docker info`)
- `podman:<connection>` (plus connection uri in `daemon`, or `podman:local` with `"local"`)
- `lxd:<remote>`
- `bwrap:<hostname>`

```json
{
  "version": 1,
  "docker:desktop-linux": {
    "default": {
      "daemon": "3c7b...",
      "image": {
        "id": "sha256:4a91...",
        "built": true
      },
      "proxy": {
        "id": "sha256:8e12...",
        "name": "ghcr.io/lczyk/pats/egress-proxy:v1.0.0",
        "digest": "sha256:c109...",
        "pulled": true
      },
      "pats_version": "1.0.0",
      "pats_build": "release",
      "built": "2026-11-07T11:02:00Z",
      "inputs": {
        "harnesses": "9f3a..."
      },
      "components": {"claude": "2.1.319"},
      "arch": "amd64",
      "harnesses": {
        "claude": {"version": "2.1.319", "hash": "sha256:9b7b...", "tree": "7d41..."}
      }
    }
  }
}
```

key fields:

- `image`: `pinImage` object (`id`, optional `name`, `digest`, `built`, `pulled`). `id` is the image id (container
  engines), fingerprint (lxd), or manifest digest (bwrap). `pats run` starts from `id` directly, never a mutable tag.
- `layers`: intermediate layer fingerprints, bottom first (lxd).
- `proxy`: `pinImage` object for the egress proxy on `docker`, `podman`, and `lxd` when `egress:` is configured
  (omitted on `bwrap` and `host`, which run the proxy on the host).
- `pats_version` and `pats_build`: `pats_version` comes from `VERSION`. `pats_build` is `"release"` when the binary
  has no vcs stamp (`CommitSHA == ""`, e.g. a tagged module install) and a release-shaped version (`X.Y.Z`,
  optionally with `-alpha`/`-beta`/`-rc`), `"dev"` when it has no vcs stamp and a non-release version, or the git
  commit sha from go's vcs build info (with `-dirty` when the tree was dirty) on any clone build, even at a release
  tag.
- `built`: rfc3339 utc timestamp when the pin was written. inside `image` and `proxy`, `built` / `pulled` booleans
  mark images pats created or fetched itself, eligible for superseded cleanup.
- `arch` and `harnesses`: target architecture and placed cli artefacts (`harness-images.md`).
- `components`: stamped cli versions (`<cli> --version`).
- `inputs`: digests of local inputs (`provision`, `base_ref`, `context`, `image_ref`, `harnesses`) and upstream base
  digests (`upstream:<ref>`, excluding versioned `ghcr.io/lczyk/pats/*:v<release>` tags).
- `superseded`: top-level list of old owned images awaiting cleanup (omitted when empty).

locking and updates:

- `pats init` acquires an exclusive non-blocking flock on `.pats/lock` for its full duration -- the same lock held by
  `run`, `score`, and `judge` -- so concurrent commands on the same project fail immediately and `init` cannot remove
  images a live run needs.
- writing `.pats/images.json` acquires `<cache>/projects.lock` (the machine-wide lock shared with superseded cleanup;
  if it cannot be acquired or the project cannot be registered, `init` stops without pinning anything), registers the
  project in `<cache>/projects`, verifies no newly built image or harness tree was concurrently removed, updates
  `.pats/images.json` atomically under `.pats/images.lock` (write temp + rename), drops pins for sandboxes removed
  from `pats.yaml`, and then cleans superseded images.
- `pats run` reads `.pats/images.json` without writing it.

## run checks

before starting pairs, `pats run` (and `pats judge` / `pats score` for step sandboxes) validates every required pin:

- **hard stops** (print the exact `pats init` command and exit):
  - missing `.pats/images.json`, missing sandbox pin for the current target, or changed daemon id (`docker`/`podman`).
  - pinned image, proxy image, or bwrap harness tree no longer exists on the target.
  - proxy mismatch: on drivers that pin a proxy image (`docker`, `podman`, `lxd`), `pats_version` or `pats_build`
    differs from the running pats binary (the proxy speaks pats's internal protocol and must stay in lockstep).
  - missing harness cli: a cli used by a selected agent is absent from pinned `components` (`harness-images.md`).
- **warnings** (run continues with the pinned image):
  - local staleness: `inputs` changed (`provision`, `base_ref`, `context`, `image_ref`, `harnesses`), or
    `pats_version`/`pats_build` changed on a sandbox without a proxy mismatch.
  - component drift: a stamped component version differs from the sandbox's resolved cli pin (`harness-images.md`).
  - upstream staleness: an upstream image tag now resolves to a different digest.

## upstream checks

during `pats run` (and `pats judge`), upstream digest checks run in parallel with preflight under a shared 5-second
budget:

- skipped under `--offline` or when no pinned sandbox tracks an upstream ref.
- never fatal; timeouts and network errors are silently ignored.
- versioned pats release images (`ghcr.io/lczyk/pats/*:v<release>`) are not recorded or checked (they are immutable).
- **docker, podman, bwrap**: sends an anonymous `HEAD` to the registry v2 manifest endpoint (honouring
  `WWW-Authenticate` bearer realms via `oras-go`; private registries returning 401 are silently skipped) and compares
  the returned digest against `inputs["upstream:<ref>"]`. for container builds (`build:`, `provision:`, `base:`, and
  default sandboxes placing harness clis), each `FROM` ref is checked before and after the build, recording only refs
  whose digest did not move mid-build.
- **lxd**: runs `lxc image list <remote>: <alias> --format=json` and compares fingerprints.

## component versions

at `pats init`, pats stamps every cli in the sandbox's harness set by running `<cli> --version` inside the finished
image (taking the first line matching semver `x.y.z[-pre]`) and stores the result in `components` (`harness-images.md`):

- **docker, podman**: one short throwaway container (`--network=none`) running the stamp script.
- **lxd**: stamps inside the builder before publishing and saves `pats.component.<cli>` properties on the image so
  reused images do not need a fresh launch.
- **bwrap**: runs the stamp script in a session with the sandbox's harness trees stacked over the rootfs and saves
  the result in the pin entry.
- **host**: no init stamping; runs stamp host `PATH` directly and warn on drift against resolved pins.

## container engines

container drivers (`docker`, `podman`) share one engine-agnostic implementation configured by an engine table
(`src/sandbox/engines.go`). valid `driver:` values across pats are `docker`, `podman`, `lxd`, `bwrap`, and `host`.

## removing superseded images

when `pats init` replaces a pin or drops a sandbox removed from `pats.yaml`, any old image (or layer) marked
`built: true` or `pulled: true` is queued in `superseded` and pruned after the new pin is saved:

- images neither built nor pulled by pats (e.g. a pre-existing local `image:` tag) are never removed.
- **docker, podman**: checks every project listed in `<cache>/projects` (cleaning stale entries) and removes a
  superseded image only if no other project pins it and no container or child image references it. moved or deleted
  projects no longer at their recorded path, and other users sharing the same docker daemon, are not seen by this
  check; if an image they still need is removed, they need another `pats init`.
- **lxd**: skips run-private aliases and removes a superseded image only when unused for at least 30 days (by
  `last_used_at`, falling back to `uploaded_at`), so other projects sharing the same lxd remote are not broken; a
  project on another machine idle for more than 30 days can still have its image removed and needs another `pats init`.
- removals that fail (e.g. an image held by a running container or a busy remote) stay in `superseded` and are retried
  by later `pats init` runs. removed and kept images are logged.

## lxd specifics

- **content-keyed aliases**: images are published under `pats-img-<key>` with properties `pats.role`, `pats.version`,
  `pats.sandbox`, `pats.inputs`, `pats.stamped`, and `pats.component.<cli>`.
- **layer keys**: every layer hashes its base fingerprint, `provisionerVersion`, vm flag (plus `vmnet=1` for vms),
  and `pats_version`. base layers additionally hash `Argv`, placed harness lines, and material; `provision` layers
  hash the `provision` script, arguments, and `<pats root>/bin`; proxy images hash `pats_version` + target arch on
  release builds (`releaseBuild()`), or the staged proxy material including the pats binary's bytes on dev builds.
- **publish**: uses `zstd` compression (falling back to the server default with a warning if unsupported). `--force`
  publishes afresh and repoints the alias atomically via `PUT /1.0/images/aliases/<name>`.
- **claims**: each builder publishes under a run-private alias (`pats-img-<key>-<token>`) first, then races
  `lxc image alias create pats-img-<key> <fp>`. the winner keeps its image and drops its private alias; a concurrent
  loser sees the existing alias, deletes its private image, and uses the winner's fingerprint (under `--force`, it
  instead repoints the alias atomically via `PUT /1.0/images/aliases/<name>`).
