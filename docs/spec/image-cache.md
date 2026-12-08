# image cache for init

`pats init --image-cache <dir>` imports pre-exported lxd container images from a local directory whenever the target
lxd server lacks an alias `init` needs (either an image `init` would otherwise build, or a local `image:`/`base:`
alias named in `pats.yaml`). see `init.md` for pinning and `lxd.md` for image builds.

## directory contract

- **read-only to pats.** `init` never writes, deletes, renames, lists or locks anything in `<dir>`. no other command
  reads it, and it is not a `pats.yaml` or machine-file key.
- **flat directory of unified tarballs.** one file per alias, named `<alias>.tar` plus at most one compression suffix
  (`.gz`, `.zst`, `.xz`, `.bz2`, `.lzma`) -- the exact output of `lxc image export`:

  ```
  <dir>/
    pats-img-698f4b620d581910e96af84b.tar.zst
    my-rock.tar.zst
  ```

  lookup checks only those six filenames. if multiple extensions exist for the same alias, the newest modification
  time wins.
- **alias safety (`cacheName`).** lookup runs only when the alias is a single local path element (`filepath.IsLocal`),
  non-empty, has no `/`, `\`, `:` or nul byte, does not start with `.`, and is not all hex digits (hex prefixes remain
  fingerprint lookups so ambiguous prefixes still error).
- **regular files only.** symlinks, directories, fifos and other non-regular entries are skipped with a warning.
- **unified container images only.** split images (including vm images) export as two files under other names and
  are never read; vm sandboxes (`vm: true`) and non-lxd drivers skip the image cache entirely.
- **properties travel in the tarball.** `metadata.yaml` inside the archive preserves `pats.role`, `pats.inputs`,
  `pats.version` and component stamps across export/import, and for unified images the tarball's sha256 equals the
  lxd image fingerprint.

## populating the cache

after an `init` that built images on remote `$r` (the client's default remote unless the sandbox sets `remote:`):

```sh
r=$(lxc remote get-default)
lxc image list "$r:" --project pats --format json |
  jq -r '.[].aliases[].name | select(test("^pats-img-[0-9a-f]{24}$"))' |
  while read -r a; do lxc image export "$r:$a" "$dir/$a" --project pats; done
```

json output avoids table/csv folding on multi-alias images, and the regex skips run-private aliases (which carry a
token suffix). hand-made images are exported by their alias: `lxc image export my-rock "$dir/my-rock"`.

## import flow

an alias already present on the lxd server always wins and the directory is not read. when the server lacks the
alias and a regular file matches:

1. **hash the file** (`fileSHA256`) to learn its fingerprint before contacting the server.
2. **import if absent.** if the server does not already hold that fingerprint, run `lxc image import` with no alias.
   if the server refuses (e.g. a concurrent `init` imported the same file), re-check the fingerprint and continue if
   it is now present.
3. **verify built images (`builtAs`).** for an image `init` would otherwise build (`lxd.image`), require
   `pats.inputs == key` and `pats.version == <current pats version>` on the imported image. a mismatch warns and
   falls back to building without creating the alias. named `image:`/`base:` files are not property-checked.
4. **attach the alias** via `lxc image alias create` (never `lxc image import --alias`, which re-points an existing
   alias and would clobber a concurrent build). if another `init` created the alias on a different fingerprint
   meanwhile, use that alias's image and leave the imported one unaliased.

lookup happens in `lxd.resolve` (for `Resolve` and build `Base`) after server alias/fingerprint lookup fails, and in
`lxd.image` via `importCached`. `lxd.fingerprint` itself never imports, because claim, cleanup and run checks must
read server state only.

failure handling:

- if reading, hashing, importing or checking properties fails, `init` re-checks the server for the alias in case
  another `init` created it meanwhile.
- if that re-check itself fails transiently (not "not found"), `importCached` returns `*aliasUnknown` rather than
  building over an unknown server state.
- otherwise: a built image logs a warning and falls back to building; a named `image:`/`base:` lookup includes the
  cache failure in the returned error (silent if another `init` created the alias meanwhile).
- imported images left unaliased (failed check, lost alias race, interrupted import) remain in the `pats` project
  until `pats clean --all` removes them; they can make a short fingerprint prefix ambiguous until cleaned, and are
  reused by fingerprint on retry.
- `user.pats.run`, `user.pats.owner` and `user.pats.created` properties stay the exporting machine's; `pats clean`
  only reads them beside run-private aliases, which imports never create.

## named images, layers and `--force`

- **named `image:` and `base:`.** local aliases missing on the server are imported from `<dir>` under that alias;
  fingerprints and `remote:alias` refs bypass the directory. imported `image:` entries are pinned as found (never
  removed by pats), keep unchanged semantics (no provisioning, no harness placement), and record whatever stamps
  they carry. imported `base:` entries feed their fingerprint into the derived layer's key. runs follow pins and
  never read `--image-cache`.
- **layers.** an lxd sandbox has up to three cached images (pats's base/harness layer, the project's `provision`
  layer, and the proxy image), each resolved and imported in order. because the upper layer's key includes the lower
  layer's fingerprint, importing the lower layer first preserves its fingerprint and lets the upper layer hit its
  cache file too. if a lower layer falls back to building, its new fingerprint produces a new upper key and the
  upper layer builds as well. a remote `base:` (such as `ubuntu:26.04`) still contacts the remote to resolve its
  fingerprint even when every layer is cached; a local `base:` alias in `<dir>` needs no remote.
- **`--force`.** rebuilds every layer rather than importing built layers from `<dir>`, while still resolving a
  missing local `base:` alias from `<dir>`. an existing server alias for `image:` or `base:` is never overwritten by
  `--force`.

## limits and trust

- **trust boundary.** anyone who can write `<dir>` is trusted with the lxd server and every project sharing its
  `pats` project aliases; lxd parses the tarball on import before any sandbox starts. anyone who can read `<dir>`
  receives everything baked into the image, so never bake secrets into cached images or expose private caches to
  untrusted forks.
- **damaged but valid imports.** a file that imports and passes property checks yet fails to stamp or boot will fail
  later; delete both the file and the alias on the server to recover.
- **remote servers.** exporting and importing cross the client link, which adds transfer time.
- **ci cache keying.** key ci caches on what changes images (`pats.yaml`, provision scripts, pats version) and
  export only after a miss so stale images do not accumulate across cache restores.
