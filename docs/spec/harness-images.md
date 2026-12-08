# harness images and cli placement

the published pats sandbox image holds ubuntu and common tools, with no harness clis baked in. at `pats init`, pats
fetches the pinned per-arch artefacts for the clis each sandbox's agents use, checks their sha256 digests, caches
them on the host, and places them into the sandbox image.

## artefacts, pins, and target architecture

artefacts and default pins live in the `clis` table (`machine-file.md`), and a project's `pats.yaml` may override a
cli's version and hashes per harness (`harness-registry.md`). supported architectures are `amd64` and `arm64`.

to compute hashes for a new version:

```
pats harness pin <cli> <version>
```

this downloads every architecture's artefact for `<cli>` at `<version>`, stores each file in the local artefact cache
under its sha256, and prints both the `clis` yaml snippet (for `machine.yaml` or defaults) and the project
`version`/`hash` block (for a `pats.yaml` harness item).

pats resolves a sandbox's target architecture from where the image runs, not from the host running `pats init`:

- **docker, podman**: the base image's architecture (`image inspect --format {{.Architecture}}`), read after pulling
  the base so a cross-arch image gets matching clis.
- **lxd**: the lxd server's architecture.
- **bwrap**: the host's `GOARCH`.

any architecture other than `amd64` or `arm64`, or a pin missing that architecture's hash, fails `pats init`.

## sandbox harness set and eligible sandboxes

a sandbox's harness set is the union of `cli` entries across every agent in the whole config that runs in that
sandbox (including judges), independent of `-S`, `-a`, or `-t` filters. a single sandbox holds one set of clis so
partial inits do not churn the image.

- harnesses without `cli` add nothing.
- image-brought clis (not present in `clis`) are stamped and verified on `PATH`, never fetched or placed.
- steps-only sandboxes (`step-sandbox.md`) have an empty harness set.

placement runs on every composed sandbox image -- one with neither `image:` nor `build:` -- under `docker`,
`podman`, `lxd` (default, `base:`, and `provision:`), and `bwrap` (default only; `bwrap` refuses `base:`,
`provision:`, and `build:` at config load).

- **`image:` and `build:` sandboxes**: nothing is placed; init only stamps the image and verifies every cli in the
  set is on `PATH`.
- **`host` driver**: nothing is placed (`init.md`); runs check the host `PATH` and warn on version drift.

## fetch and cache

only `pats init` and `pats harness pin` fetch artefacts; `pats run` never downloads them.

- cache directory: `<cache>/harness/<sha256>` (`cache-dir.md`), shared across projects, sandboxes, and drivers.
- before using a cached file, pats re-hashes it. if it no longer matches, pats downloads a fresh copy to a `fetch-*`
  temporary file in the cache directory and atomically renames it over the cached path once verified (never unlinking
  first, so concurrent readers stay safe).
- downloads stream through sha256 with a 2 GiB cap, follow redirects, and honour standard `HTTP_PROXY`/`HTTPS_PROXY`
  environment variables.
- a hash mismatch deletes the temp file and fails init, naming the cli, version, arch, url, and both hashes.
- `pats clean --all` removes cached artefacts while sparing `fetch-*` temp files younger than one hour.

## tree layout

each fetched artefact is unpacked into a small directory tree laid over `/`:

```
opt/pats/harness/<cli>/...      # unpacked tar.gz contents, or executable copied as <cli> (0755)
usr/local/bin/<cli>             # symlink -> /opt/pats/harness/<cli>/<bin or cli>
```

unpacking enforces safe layer rules: paths escaping the tree and symlinks escaping the tree are refused, device nodes
are skipped, setuid/setgid bits are cleared, and `bin` is checked inside the tree root (`os.OpenRoot`). parent
directories (`opt`, `usr/local/bin`, and the tree root) are forced to `0755` regardless of host umask, and owner
read/exec bits are mirrored to group and other so root-owned trees remain executable by non-root sandbox users.

## placement by driver

layer order is always base -> harnesses -> project `provision`, so `provision` scripts can see and configure the
installed clis, and editing `provision` reuses the base and harness layers.

- **docker, podman**: `provisionDockerfile` emits `# <line>` and `COPY --chown=0:0 --from=pats-harness-<cli> / /`
  for each cli (in sorted cli order) via named `--build-context` directories, placed between `FROM` and `provision`.
  a default sandbox with a non-empty harness set is built (pull base + copy trees); with an empty set it is pulled
  only. `--force` re-pulls pats's own sandbox base afresh before building on it (a project `base:` is pulled only
  when absent), and built default sandboxes track their base upstream.
- **lxd**: pats's base layer installs its tools on default `ubuntu:26.04` and places the set's trees (for a `base:`
  sandbox, the base layer places the trees alone on top of that base). each tree is unpacked locally, pushed to
  `/pats-harness` after the layer's step, and only `/opt/pats/harness/<cli>` and `/usr/local/bin/<cli>` are copied
  into place as `0:0`, leaving existing parent directory modes and ownership untouched. project `provision` runs in
  the layer above.
- **bwrap**: each tree is unpacked once into `<cache>/bwrap/harness/<tree>/` via `<tree>.new` and atomic rename under
  `<tree>.lock`. sessions stack the pinned trees in sorted cli order as overlayfs lower dirs above the rootfs,
  holding shared locks on both rootfs and trees. `pats clean --all` removes unused trees (renaming aside before
  deletion) and keeps trees locked by running sessions.

## keys, stamps, pins, and run checks

each placed artefact is identified by the line `<cli> <version> <arch> <sha256> <bin>` (download urls are excluded,
so switching mirrors does not invalidate images).

- the bwrap tree id is the sha256 of that line. image keys (dockerfile comments, lxd layer keys, and `inputs.harnesses`
  in `.pats/images.json`) hash the sorted lines of the sandbox's set.
- **stamping**: init stamps every finished image by running `<cli> --version` for each cli in the sandbox's set and
  taking the first line matching semver `x.y.z[-pre]`. any cli in the set missing from stamps fails init. under
  bwrap, stamping runs over the rootfs plus stacked trees and is saved in the pin entry; the bare rootfs metadata
  file stays bare.
- **pins**: `.pats/images.json` records `arch` and `harnesses: {<cli>: {version, hash, tree}}` on each sandbox entry.
- **pair metadata**: `metadata.json` (including judge samples) copies `harnesses` as `placed` beside `components` on
  every image-pinning driver (omitted on `host`).
- **run checks**:
  - a cli missing from pinned `components` stops `pats run` before preflight naming `pats init --sandbox <name>`
    (under `host`, preflight checks `PATH`).
  - under bwrap, a missing recorded tree stops `pats run` as a missing image.
  - changing the harness set or any cli pin changes `inputs.harnesses`, triggering a local staleness warning.
  - component drift compares pinned `components` against the sandbox's resolved pins (project item pin over machine
    table).

## published sandbox image

`ghcr.io/lczyk/pats/sandbox:v<version>` contains ubuntu plus common tools (`ca-certificates`, `curl`, `git`,
`nodejs`, `npm`, `python3`, `ripgrep`), and no harness clis. clis placed by pats are linked at `/usr/local/bin/<cli>`.

## limits

- placed clis are upstream linux glibc builds; a musl `base:` (such as alpine) fails stamping unless the cli runs on
  it.
- architectures outside `amd64` and `arm64` are not supported.
- a sandbox holds one version per cli; comparing two versions of the same cli requires two sandboxes.
- self-extracting clis (such as `copilot`) may extract on first run into a fresh home; the semver stamp parser skips
  extraction banners to read the version line.
- init depends on the configured artefact urls remaining reachable when the cache is cold.
