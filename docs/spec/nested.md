# nested instances in a sandbox

the `nested` sandbox key declares whether tasks may launch nested containers or vms inside a sandbox, so pats can
configure the instance, probe nested vm devices before a pair or builder runs, refuse unsafe host-device passthrough
on container sandboxes, and record device verdicts in `metadata.json`. currently supported on the lxd driver only.

## configuration

```yaml
lxd:
  kind: sandbox
  items:
    rock-lxd:
      driver: lxd
      vm: true
      nested: vms
      provision: provision --rock
```

values:

- **`none`** (default): no declaration, no probe and no `nested` entry in `metadata.json`. this does not disable
  nesting: a profile or `config: {security.nesting: ...}` can still enable it, unchecked and unrecorded.
- **`containers`**: the sandbox may run nested containers. on an lxd container sandbox pats sets
  `security.nesting=true`; on a vm sandbox nothing extra is needed because the vm has its own kernel.
- **`vms`**: the sandbox may run nested vms (and containers). requires `vm: true` on lxd; on a container sandbox it
  is a load error because a container would require host `/dev/kvm` and `/dev/vhost-vsock`.
- **long form:** `nested: {run: containers|vms, required: true|false}` (`required` defaults to `true`). with
  `required: false`, the probe still runs and is recorded, and the pair or builder continues on failure.

load-time rules:

- `nested` other than `none` on any driver except `lxd` is a load error.
- `nested: vms` without `vm: true` is a load error (`vm` stays explicit rather than being inferred silently).
- with `config: {security.nesting: ...}`: on a vm sandbox, any `security.nesting` key is a load error (lxd refuses
  it on vms); on a container sandbox, a falsy value (`false`, `0`, `no`, `off`) contradicts `nested: containers`/`vms`
  and fails load, while a truthy value emits a warning that `nested` sets it.
- `nested` is a sandbox key, so pairs and in-sandbox steps (`step-sandbox.md`) receive the same instance setup.
- **sizing.** an lxd vm without `limits:` gets lxd's defaults of 1 cpu and 1 GiB of memory, which is too small to run
  nested vms or provision a nested lxd. sandboxes using `nested: vms` should set explicit `limits.cpu`,
  `limits.memory` and `limits.disk` large enough for the guest vms and nested images (these limits are also applied
  to `pats init` builders for `nested: vms`).

## host-device refusal on container sandboxes

for every lxd container sandbox, regardless of `nested`, `checkDevices` (`src/sandbox/lxd_session.go`) inspects the
expanded instance config before first start and refuses any `unix-char` or `unix-block` device that exposes host
kvm or vsock:

- by `source` or `path`: `/dev/kvm`, `/dev/vhost-vsock`, `/dev/vhost-net` or `/dev/vsock`.
- by `major`/`minor`: `10:232` (kvm), `10:238` (vhost-net) or `10:241` (vhost-vsock). `/dev/vsock` has a dynamic
  minor and is checked by name only.

why: host `/dev/kvm` exposes host kernel kvm ioctls to the agent, and host `/dev/vhost-vsock` opens an un-namespaced
vsock channel off the bridge that bypasses egress acls. `gpu` and `usb` devices are unaffected. the check reads
expanded lxd config only and does not resolve custom paths on a remote host filesystem.

**planned (unbuilt): host-device opt-in.** running nested vms inside a container sandbox (or another driver without a
guest kernel) is planned only as an explicit opt-in along the lines of `nested: {run: vms, host-devices: true}`.
that opt-in is not yet built; when built, it would pass host kvm/vsock devices in, mark the pair's egress as not
enforced whenever host vsock is passed, and flag it in reports.

## probing `nested: vms`

`pats nested-probe` (a hidden subcommand implemented in `internal/nestedprobe/`) is pushed to
`/usr/local/lib/pats/pats` inside the sandbox vm and executed as root after `waitReady` and before workdir/mount
pushes, so a failing host fails fast. the binary is removed with `rm -f` on every exit path.

- **binary selection.** uses `proxyBinary` for the vm's own `uname -m` architecture (`PATS_LXD_PROXY_BIN`, else the
  running linux binary if architectures match, else fetched from the published `egress-proxy` image). sandboxes with
  open or `none` egress still fetch this binary when `nested: vms` is set.
- **protocol.** the probe prints one line: `pats-nested-probe 1 <json>`. an unknown subcommand, version mismatch or
  missing line is treated as a binary mismatch (failing start under `required: true` with `PATS_LXD_PROXY_BIN` as the
  remedy, or recording `ok: null` under `required: false`).
- **checks** (all four run regardless of earlier failures):
  1. **`kvm`.** opens `/dev/kvm`, checks `KVM_GET_API_VERSION` (12), creates a vm and vcpu, maps one page of guest
     memory, sets registers and executes a tiny guest to a userspace exit on a locked os thread under a 10s timeout
     (broken by `SIGUSR1` via `syscall.Tgkill`, retried up to 50 times at 20ms; if the vcpu still refuses to exit,
     fds and mappings are leaked until probe exit so memory is not unmapped under the kernel). on amd64: real-mode
     `out` of a fixed byte to a fixed port, checking `KVM_EXIT_IO` port and payload. on arm64:
     `KVM_ARM_PREFERRED_TARGET` / `KVM_ARM_VCPU_INIT` and a store to unmapped guest memory, checking `KVM_EXIT_MMIO`
     address, length and payload (`wfi` is not used because kvm can trap it in-kernel).
  2. **`vhost_vsock_cid`.** runs `modprobe vhost_vsock` if `/dev/vhost-vsock` is missing, opens `/dev/vhost-vsock`,
     calls `VHOST_SET_OWNER` and `VHOST_VSOCK_SET_GUEST_CID` with a random cid (`3 + rand % (1<<31)`), retrying up to
     5 times on `EADDRINUSE`, then closes. verifies the device accepts a guest cid (not full virtqueue transport).
  3. **`vsock`.** checks that `/dev/vsock` exists and opens (nested lxd checks it before starting vms; end-to-end
     guest-to-host vsock is already exercised by `lxc exec` via `lxd-agent`).
  4. **`vhost_net`.** opens `/dev/vhost-net` and records the result; optional and not required for `ok: true` (qemu
     runs without it, slower).
- **errors.** under `required: true`, failed checks wrap `ErrLaunch` as `*sandbox.NestedError` with specific hints
  (`kvm_intel.nested`/`kvm_amd.nested` on amd64, cpu/kernel on arm64, modprobe/ioctl error for `vhost-vsock`, missing
  `/dev/vsock`), joining multiple failures with `; and ` and pointing to `docs/spec/nested.md`.
- **image build (`pats init`).** a builder vm for a `nested: vms` sandbox receives the sandbox's `limits.*` (cpu,
  memory, root disk) and runs the same probe before provisioning. under `required: true`, failure aborts `init`
  before provisioning; under `required: false`, it logs a warning and continues. built images stamp no nested
  verdict: each pair still probes at start because an image may move to another server.

## `nested: containers`

`nested: containers` runs no start-time probe. on a container sandbox it only means pats set `security.nesting=true`
(on a vm, nothing). it does not guarantee every nested runtime starts: for example, docker on overlayfs may still
need `security.syscalls.intercept.*` in `config:`, and containers cannot load missing host kernel modules.

## egress of nested guests

a nested guest's network traffic leaves through the sandbox's nic:

- **open egress.** nested guests reach the network as the sandbox does.
- **egress policy.** proxied sandboxes have no default route; a nested lxd's default nat bridge (`lxdbr0`)
  masquerades guests behind the sandbox's static address, letting them reach the proxy on the bridge subnet and
  nothing else. suites must plumb proxy env, pats's ca trust bundle and `core.proxy_https` into nested lxd/guests
  themselves. bridged or macvlan guest addresses do not match the acl's single source rule and fail closed.
- **`egress: none`.** the sandbox has no nic (`checkDevices` refuses any extra nic), so nested guests have no network
  path out.
- **known vm limit.** every lxd vm has a guest-to-host vsock for `lxd-agent` outside the bridge acl. lxd
  authenticates its own listener, but any other host vsock listener is reachable regardless of `nested`. egress
  guarantees cover network traffic only.

## metadata and reports

every pair on a sandbox with `nested` other than `none` writes a `nested` object to `metadata.json` (populated from
`Session.Nested()` on start or `*sandbox.NestedError` on failed start):

- **`containers`:** `{"asked": "containers", "set": "security.nesting"}` on a container, or
  `{"asked": "containers", "set": null}` on a vm (no `required` or `ok` fields).
- **`vms`:**

  ```json
  "nested": {"asked": "vms", "required": true, "ok": true,
             "kvm": "ok", "vhost_vsock_cid": "ok", "vsock": "ok", "vhost_net": "missing"}
  ```

  - `ok`: `true` when all required checks passed, `false` when the probe ran and a required check failed, or `null`
    when the probe could not run (missing/mismatched binary, timeout, exec failure).
  - `kvm`, `vhost_vsock_cid`, `vsock`, `vhost_net`: `ok`, `missing` (no node), `failed` (node present, ioctl failed),
    or `unknown` (only when `ok` is `null`).
  - `reason`: present when `ok` is not `true`.

`ok: true` is a start-time device check, not a guarantee that nested lxd is installed, configured or able to boot a
particular guest image. reports flag pairs that ran under `required: false` without passing
(`nested devices not ok (nested: vms, required: false; ran anyway): ...`).
