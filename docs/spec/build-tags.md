# drivers behind build tags

pats can omit optional sandbox drivers at compile time using go build tags, so a reduced build such as the strict
snap (`docs/spec/snap.md`) leaves out drivers it cannot use.

## tags

each tag is named for the driver it excludes:

- `nohost`: leaves out the host driver (`src/sandbox/host.go`, `//go:build !nohost`) and disables host steps
  (`docs/spec/step-sandbox.md`), so no user code runs in pats's own environment.
- `nobwrap`: leaves out the bwrap driver (`src/sandbox/bwrap.go`, `src/sandbox/bwrap_image.go`, `//go:build !nobwrap`).
- `nopodman`: leaves out podman (`src/sandbox/engine_podman.go`, `//go:build !nopodman`).

using one tag per driver rather than a single profile flag keeps each exclusion self-describing. a native build sets
no tags and includes every driver; the strict snap sets `nohost,nobwrap,nopodman`. docker and lxd have no tags
because nothing needs a build without them.

`pats --version` reads `-tags` from `debug.ReadBuildInfo()` (`internal/version/version.go`) and appends `(tags: ...)`
when tags were set.

## registry and seams

each driver registers itself from `init()` in its own file (`src/sandbox/drivers.go`), while helpers shared across
drivers live in untagged files (`paths.go`, `copy.go`, `proxy_child.go`, `tmp.go`, `lxd.go`):

- **driver registration:** `registerDriver` records a driver's constructor (`open`), pin-target reopener (`reopen`),
  optional cache cleanup hooks (`sweep` for crashed unpacks and `purge` for `clean --all`, used by bwrap), and
  `Traits`. `sandbox.Drivers()` returns the sorted names of compiled-in drivers, and `OpenTarget` / `newDriver` look
  up drivers in the registry instead of switching on names.
- **podman as an engine:** podman is an entry in the container engine table (`src/sandbox/engines.go`), registered by
  `src/sandbox/engine_podman.go` via `registerEngine` with its own `target` and `env` functions. `sandbox.IsEngine`
  queries the engine table rather than matching names.
- **traits instead of driver names:** callers outside `src/sandbox` ask `sandbox.TraitsOf(driver)` before opening a
  driver:
  - `Unboxed`: the agent runs directly on the host machine (egress is advisory).
  - `NoImages`: nothing to pin, pull, or build.
  - `HostCLIs`: harness clis come from the host's `PATH`.

## config validation

- **missing drivers (`internal/config/validate.go`):** `validateSandboxes` checks each sandbox's driver against
  `sandbox.Drivers()`. a known driver excluded from the build fails load with
  `sandbox "<name>": driver "<driver>" is not in this build`, whereas an unknown name reports an unknown driver.
  per-driver schema checks remain active in every build.
- **host steps (`internal/config/steps.go`):** host steps (`stage`, `prompt-cmd`, `collect`, `score`) are allowed
  without a `step-sandbox` only when a registered driver has `Traits.Unboxed`. in a `nohost` build, any host step
  without a `step-sandbox` fails load with `<what>: <step> needs a step-sandbox: this build runs no host steps`.

## ci and tests

driver-specific test files carry the matching `//go:build` tag, and cross-driver test tables draw from
`sandbox.Drivers()`. `.github/workflows/checks.yml` runs a `tagged` job (`go vet -tags nohost,nobwrap,nopodman ./...`
and `go test -race -tags nohost,nobwrap,nopodman ./...`) on every change and release so reduced builds stay green.
