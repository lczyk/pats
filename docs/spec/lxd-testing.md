# lxd driver testing

the lxd driver is tested without a real lxd server using a state-tracking fake behind the shared `process` and
`runner` seams (`sandbox-seams.md`), backed by contract scenarios and e2e tests against a real server.

## fake lxd server (`lxdfake_test.go`)

`fakeServer` implements `runner`, modelling an lxd 5.21 server for the `lxc` cli argv the driver emits. flags are
parsed by name (`--project`, `-c`, `-d`, `-n`, `-p`, `--vm`, `--force`, `--storage`, etc.) rather than position, and
any unknown subcommand, flag or rest path fails the test so coverage is never assumed.

state tracked:

- projects, profiles (merged into `expanded_config` and `expanded_devices` so `checkDevices` is exercised faithfully),
  instances (state, config, devices, per-instance file trees for tar `Push`/`Pull`), networks, acls, images
  (fingerprint, aliases, properties, optional compression refusal), storage pool usage and operations.
- slow operations (`slow`): `init` or `launch` can block until the client context ends and finish on a later call,
  exercising `deleteInstance` racing an in-flight create (`fizz/lxd_delete.fizz`).
- hooks for concurrency and fault injection: `faults`, `before` (interleaving another client's mutations),
  `importSeen`, `cutEnvs` (truncated env scripts), `agent` callback for non-probe execs, and probe overrides
  (`offline`, `upstream`, `canary`, `hostile`).

older argv-pinning fakes (`fakeLXC`) remain for tests asserting exact cli command syntax.

## named probes (`probes.go`)

every in-instance shell probe whose output the driver parses (`ready`, `route`, `online`, `canary`, `reach`,
`hostile`, `agent-user`, `proxy-user`) is a `probe` value invoked as `<shell> -c <script> <name> <args>...`. `$0` is
the probe name, so fakes dispatch on `$0` instead of fragile substring matching, and each verdict parser
(`canaryVerdict`, `reachVerdict`, `hostileVerdict`, `groupsVerdict`, `uidVerdict`) has unit table tests.

## fault sweeps and server tests (`lxd_server_test.go`)

sweeps inject faults at each `lxc` call index `0, 1, 2, ...` across four fault modes (daemon error, client error
after the server acted, context cancelled before the server acted, context cancelled after the server acted):

- covered entry points: `TestLXDSweepStart` (egress `none`, `open`, policy; container and vm), `TestLXDSweepStartSudo`,
  `TestLXDSweepClose`, `TestLXDSweepImage`, `TestLXDSweepClean`.
- invariant: after each faulted run and `Shutdown`, zero resources bearing the run's token remain on the server (only
  shared caches such as `pats-img-<key>`, `patsup` and the `pats` project). when the faulted call was itself a
  removal, the leftover must be removed by the next `clean` once the run is dead; `clean` never waits on an in-flight
  create, so those go on the following clean.
- additional scenarios: `TestLXDKilledCreate`, `TestLXDTwoProcesses`, `TestLXDFirstUseRace`,
  `TestLXDCleanCreateInFlight`, `TestLXDEnvScriptCutShort`, image copy/publish/compression tests, and `TestLXDLease`
  on `manualClock` (verifying `fizz/lxd_lease.fizz` requirements and pinning its accepted clock-skew window).

`testProcess` shrinks timings to milliseconds so sweeps complete without real sleeps (~10s under `-race`).

## registry mock (`registry_test.go`)

`process.reg` injects an http client and base url into `fetchImageFile`, letting `registry_test.go` serve responses
from `httptest` (missing arch in index, bad manifest or layer digest, binary absent from layer, token refusal).

## contract tests (`lxd_contract_test.go`)

`TestLXDContract` runs seven scenarios encoding real lxd behaviours assumed by `fakeServer`:

1. remote `image list` and `image info` fingerprint lookup.
2. missing instance reports "not found".
3. missing project query reports "not found".
4. `network acl create` rejects duplicate names.
5. deleting an in-use acl or network is refused.
6. published image alias uniqueness and property listing.
7. in-flight create operation names its instance and refuses concurrent delete (accepting both lxd 5 "not found" and
   lxd 6 `busy running a "create" operation`).

scenarios run against `fakeServer` in unit tests and against a real server when `PATS_LXD_E2E=1` (and in ci), catching
drift between `fakeServer` and newer lxd releases.

## end-to-end tests (`lxd_e2e_test.go`)

gated by `PATS_LXD_E2E=1` (with optional `PATS_LXD_E2E_GOARCH` when cross-building the linux proxy binary for a
remote server's architecture). exercises host-level networking (`br_netfilter`, docker `FORWARD` policy, nftables,
dnsmasq) that fakes cannot model:

- `TestLXDE2E`: egress `none`, `open` and policy, `pats` user groups, sync, and exec cancellation.
- `TestLXDE2EPlacesHarness`: harness cli placement into built images.
- `TestLXDE2EImageCache`: export, removal and `--image-cache` import preserving fingerprint and properties.
- `TestLXDNestedE2E`: `nested: vms` probing and nested guest traffic through the proxy.
