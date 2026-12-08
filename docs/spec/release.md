# github releases

pushing a `v$VERSION` tag publishes a github release (`.github/workflows/release.yml`) with native binaries (no build
tags, every driver included) and a `checksums.txt` of their sha256 sums.

## artefacts

each release ships four tarballs plus `checksums.txt`:

- `pats_<version>_linux_amd64.tar.gz`
- `pats_<version>_linux_arm64.tar.gz`
- `pats_<version>_darwin_amd64.tar.gz`
- `pats_<version>_darwin_arm64.tar.gz`

each tarball unpacks a `pats_<version>_<os>_<arch>/` directory holding `pats`, `LICENSE`, and `README.md`. binaries
are static (`CGO_ENABLED=0`), built with `-trimpath`, and not upx-compressed. darwin binaries are not signed or
notarised, so browser downloads are quarantined by gatekeeper while `curl` downloads are not. `make dist` builds the
same tarballs and `checksums.txt` locally into `./dist`.

the github release is independent of the snap (`docs/spec/snap.md`) and the container images (`publish_images.yml`):
the same tag triggers all three and none waits on the others.

## workflow

on a `v*` tag push (one run per tag):

1. `version`: verifies the tag equals `v$(cat VERSION)` so shipped binaries report the tag's version.
2. `checks`: runs `.github/workflows/checks.yml` (native build/lint/test and `-tags nohost,nobwrap,nopodman` vet/test).
3. `dist`: runs `make dist` and verifies the `linux/amd64` binary's `--version` matches the tag version from a clean
   tree (not `dirty`).
4. `release`: creates a draft release (marked `--prerelease` if the version has a `-` suffix, with github-generated
   notes from the pull requests since the previous `v*` tag, since older tags have no release to start from), uploads
   all tarballs and `checksums.txt` with `--clobber`, and publishes it (`--draft=false`). a failed upload leaves a
   draft rather than a partial public release, and a re-run resumes into that draft.

## homebrew formula

this repository is its own homebrew tap (`brew tap lczyk/pats https://github.com/lczyk/pats`, tapped by url since the
repo is not named `homebrew-*`). `Formula/pats.rb` is a binary formula over the four release tarballs, for macos and
linux on arm and intel.

the formula is updated manually after a stable release publishes, never by a bot (sha256 sums exist only after
publish, and a bot would need write access to `main`). `make formula V=X.Y.Z` runs `hack/formula.sh` against that
release's `checksums.txt`; pre-releases are rejected.

`lint_and_test.yml`'s `formula` job fails whenever `Formula/pats.rb` does not match the newest stable github release,
then runs `./hack/brew_check.sh` (`brew style`, `brew audit --strict --online`, `brew install`, `brew test`) in the
homebrew image. between a release publish and the formula commit, brew serves the previous version and the job stays
red. `ci-ok`, the check `main` requires, does not need it, so the red job holds no merge.

## harness cli pins

built-in cli pins live in `internal/machine/defaults.yaml` (embedded in the pats binary; the published sandbox image
installs base tools only and bakes in no harness clis, see `docs/spec/harness-images.md`). pins stay fixed between
releases, and dev builds use whatever `internal/machine/defaults.yaml` in their tree pins.

before cutting a release:

1. bump each built-in cli in `internal/machine/defaults.yaml` to its latest stable version: run
   `pats harness pin <cli> <version>` to print the updated pin block (`version` and per-arch `amd64`/`arm64` sha256
   hashes) and paste it into `internal/machine/defaults.yaml`.
2. run ci (`lint_and_test.yml` and `snap.yml`, including the e2e and spread suites) against the bumped set.
3. list the pinned cli versions in the release notes, calling out any cli held back.

## cutting a release

1. update harness cli pins in `internal/machine/defaults.yaml` (see above) and open a `release: vX.Y.Z` pull request
   bumping `VERSION` (this runs the full snap spread suite in `snap.yml`).
2. merge, tag the merge commit `vX.Y.Z`, and push the tag.
3. once `release.yml` publishes a stable release, run `make formula V=X.Y.Z` and commit `Formula/pats.rb`.

tags up to `v1.0.1` predate this workflow, have no release tarballs, and get none.
