# the lxd driver

the lxd driver runs each sandbox as a canonical lxd system container or virtual machine through the `lxc` cli, local
or remote. it builds on the shared driver seam (`sandbox-seams.md`) and egress material (`egress_material.go`).
transient error retries and delete safety are in `lxd-retry.md`; test seams in `lxd-testing.md`; `--image-cache` in
`image-cache.md`; nested containers and vms in `nested.md`.

## project and server layout

- instances, images and profiles live in an lxd project named `pats`, created on first use with
  `features.images=true`, `features.profiles=true`, `features.networks=false` and `features.storage.volumes=false`.
- bridges and network acls live in the `default` project (a bridge in a non-default project requires ovn). where an
  admin restricts the project, `restricted.containers.nesting=allow` permits nested lxd and
  `restricted.networks.access` must admit `patsbr*` and `patsup`. a restricted client certificate that cannot create
  the project receives an error with the admin command to run once.
- the `pats` project's `default` profile is empty, so pats attaches every instance's root disk (on the storage pool
  used by the `default` project's `default` profile) and nics explicitly. `profiles:` entries name profiles in the
  `pats` project.
- run-owned resources (instances, builders, proxies, pair bridges, acls, run-private images) carry
  `user.pats.run=<token>`, `user.pats.owner=<host>/<uid>` and `user.pats.created=<unix>` (images as properties).
  `patsup` and cached images belong to no run.

## configuration and validation

```yaml
lxd:
  kind: sandbox
  items:
    armstrong-vm:
      driver: lxd
      remote: armstrong          # lxc remote; omitted -> cli's default remote
      vm: true                   # omitted -> system container
      base: ubuntu:26.04         # omitted -> the pats sandbox image
      provision: provision-box   # shell script (bin/provision-box) or inline; once per image, as root
      sudo: false                # sandbox default; task can override
      max-parallel: 2
      limits:
        cpu: 4
        memory: 8GiB
        disk: 20GiB
      profiles: [...]
      config:
        limits.cpu.allowance: 50%
      nested: vms                # none | containers | vms (nested.md)
      egress: ...
```

- **per-driver validation.** `remote`, `vm`, `profiles`, `config`, `limits.disk`, `sudo` (sandbox or task) and
  `nested` (other than `none`) are `lxd`-only and fail at load under `docker`/`podman` (`sudo: true` is refused under
  docker/podman because the container agent runs as the host uid with no passwd entry). `build:` (dockerfile) is
  `docker`/`podman`-only and refused under `lxd`; use `base:` + `provision:` or prebuilt `image:`. `bwrap` and `host`
  refuse `remote`, `vm`, `profiles`, `config`, `sudo`, `limits`, `build`, `base` and `provision` (and `host` refuses
  `image` and `egress: none`, requiring `sand-not-boxed: true`).
- `raw.*` keys in `config:` are refused at load and in expanded instance config because they can attach devices
  invisible to expanded device inspection, which would break egress enforcement (including `open`'s acl).
- every instance is created with `lxc init`, its expanded config (`lxc config show --expanded`) verified by
  `checkDevices` while stopped, and only then started: any foreign nic fails start (under `egress: none`, any nic at
  all), `raw.*` config fails start, and on container sandboxes host kvm/vsock devices fail start (`nested.md`).

## execution and files

- **agent user.** the agent runs as user `pats` (at the next free uid, since ubuntu images already have `ubuntu` at
  1000; created at start on a prebuilt `image:` if missing), never as plain root, because harnesses refuse their
  permission-bypass flags as root (e.g. claude code without `IS_SANDBOX=1`). exec starts through
  `setpriv --init-groups` so supplementary groups added during `prepare` (e.g. `usermod -aG lxd pats`) take effect;
  if an image lacks `setpriv`, exec falls back to `lxc exec --user --group` without supplementary groups.
- **environment and secrets.** normal execs pass environment variables over stdin via `envScript` / `envArgv`
  (retried on short stdin via `retryEnvLost`) so secrets never appear in `lxc`'s argv. `lxc exec --env` is used only
  when stdin carries a tar stream (`Push`/`Pull`), where only non-secret egress env rides.
- **files and binds.** `Push`, `Pull` and `Sync` stream tar archives over exec, encoded and decoded in go on the
  host. `Sync` pulls writable binds into a sibling temp dir first, writing every entry through `os.Root` (paths
  escaping the destination refused, symlinks created last); a pull that fails leaves the host copy untouched, while
  replacing the host copy clears the destination and renames entries sequentially (so a local replacement failure can
  leave partial contents). read-only binds strip group/other write and setuid/setgid bits (root-owned), support mount
  `Masks` (empty dirs), and `readOnlyHeld` refuses read-only binds under writable binds, under any ancestor owned by
  the agent user (even with the sticky bit set), or under a group/world-writable non-sticky ancestor.
- **`HandOver`.** runs once before the agent: chowns root-created workspace files to `pats` and writes or removes
  `/etc/sudoers.d/pats` according to the pair's effective `sudo`, so one cached image serves both `sudo: true` and
  `sudo: false`.
- **cancellation.** a task deadline kills the agent's processes (`pkill -u pats`) while keeping the instance so files
  still sync back; cancelling a root step stops the instance.
- **`-j auto`.** uses the lxd server's cpu count.

## instances per pair

each pair gets a fresh container or vm (and its own bridge, acl and proxy unless `egress: none`), deleted on `Close`.
provisioned images disable cloud-init so launches skip first-boot setup. stateful vm snapshots are not used (they do
not complete reliably on loop-backed zfs).

transient `lxc` link errors on reads/idempotent writes, `Pull`/`Sync`, server setup and `Start` creates are retried up
to `lxdTries` (3) times (`lxd-retry.md`); `prepare`, handover scripts and the agent exec are never retried.

## images

- **cache key (`imageKey`).** sha256 over `provisionerVersion` (`"2"`), base fingerprint, `vm` bool, pats version,
  `vmnet=1` (for vms), and either `spec.Key` (for release proxy images) or provision argv, harness artefact entries
  and the `bin/` material walk. published as `pats-img-<hash>` in the `pats` project.
- **resolution (`fingerprint`).** local refs query lxd's rest api (`/1.0/images/<fp>`, `/1.0/images/aliases/<ref>`,
  `/1.0/images?recursion=1` for hex prefixes); `remote:alias` refs use `lxc image list`.
- **uplink (`patsup`).** builders and egress proxies reach outbound networks through `patsup` in the `default`
  project (`ipv4.address=auto`, nat on, ipv6 off), created on first use (`pats clean` leaves it; `--all` removes it
  when unused). `PATS_LXD_UPLINK` (`Options.Uplink`) substitutes an existing bridge where new bridges cannot forward.
  builders run the sandbox author's own script (trusted like a dockerfile) and get no egress policy; agent instances
  never join `patsup`.
- **build flow.** on a cache miss (and after `--image-cache` lookup for container images, `image-cache.md`), pats
  launches a builder from `base`, pushes the provision script, `bin/` and any harness artefacts (placing clis under
  `/opt/pats/harness/<cli>` and `/usr/local/bin/<cli>`, `harness-images.md`), runs provisioning as root, stops the
  builder, runs `lxc publish --compression zstd` (falling back with a warning if unsupported) under run-private alias
  `pats-img-<hash>-<token>`, deletes the builder, and claims `pats-img-<hash>` via `image alias create` (never
  `publish --reuse`, which could swap an image under a running pair). if another run claimed the alias first, pats
  uses that image and deletes its own. `bin/` crosses machines (e.g. a mac driving an x86_64 server), so it may hold
  only scripts and linux binaries for the server's arch; pats does not check their architecture, so a mismatched
  binary fails when run inside.
- **vm images.** vm builds replace cloud-init's netplan with `50-pats.yaml` matching `e*` with `dhcp4: true`,
  because pair vms set `agent.nic_config=true` (renaming the nic to `eth0`). custom vm bases must ship `lxd-agent`.
  for `nested: vms`, builders also apply `limits.*` and run `pats nested-probe` before provisioning (`nested.md`).

## egress

lxd reuses the driver-neutral egress material (`egress_material.go`: policy, per-run mitm ca, merged trust bundle,
`PATS_EGRESS_REFUSE`, harness hosts, audit folding). every pair bridge (for both `open` and policy egress) is named
`patsbr<8 hex>` (14 chars, within linux's 15-char interface limit) and is never shared across pairs, so a single
firewall/docker/ufw rule (`patsbr+` alongside `patsup`, and `restricted.networks.access` for `patsbr*`) covers all
pair bridges. topology per mode:

- **`none`.** no nic; `checkDevices` refuses any nic on the expanded config (vm exec still works over vsock).
- **`open`.** a dedicated pair bridge (`patsbr<8 hex>`, never shared because bridge acls do not filter between
  instances on the same bridge) with nat and an acl (`security.acls.default.egress.action=allow`) dropping private,
  local, multicast, cgnat and ula ranges (`100.64.0.0/10`, `0.0.0.0/8`, rfc1918, loopback, link-local, `224.0.0.0/4`,
  `::1/128`, `fc00::/7`, `fe80::/10`, `ff00::/8`). a lan numbered with globally routable addresses is not covered,
  and `open` does not claim it is. when behind a machine proxy on the lan (`chained-egress.md`), `openRejects` carves
  out the upstream proxy ip(s) so the sandbox can reach it. lxd's dnsmasq on the bridge answers dhcp and dns to the
  host before the acl (the one host service `open` reaches; the proxy topology has none).
- **policy (`egress:` mapping).** fail-closed by topology first, acl second:
  - the pair's bridge has `ipv4.address=none` and `ipv6.address=none`, so lxd starts no dnsmasq, adds no host
    address, and installs no nat or forwarding rules. only the agent and its proxy sit on it.
  - the bridge carries an acl with both default actions `reject` (fencing the bridge-host boundary even against a
    root agent crafting a neighbour entry) and one egress allow rule for tcp from the agent's `/32` to the proxy's
    `/32` on port 8080 (needed when `br_netfilter` sends bridge frames through the host forward hook).
  - both instances get static ips from the pats egress pool on explicitly named nics (`name=pats0` on the pair
    bridge, `name=uplink0` on `patsup` for the proxy; `agent.nic_config=true` on vms), configured with `ip` over
    exec after boot so custom bases only need `iproute2`.
  - the proxy is always a container (`ubuntu-minimal:26.04` + static linux `pats` binary for the server's arch:
    `PATS_LXD_PROXY_BIN`, self if linux/arch matches, else fetched from `egress-proxy:v<version>` over https). it
    runs `pats egress run` as unprivileged user `patsproxy` with `PATS_EGRESS_LISTEN=<bridge-ip>:8080` -- never bare
    `:8080`, which would also serve the proxy on the outbound `uplink0` (`patsup`) bridge -- with ip forwarding off,
    writing audit json lines to `egress.log`. on `Close`, `closeEgress` deletes the proxy instance before stopping
    the log follower so in-flight audit lines flush cleanly.
  - preflight self-test runs `probeCanary` before the proxy starts, `probeHostile` as root when `sudo: true` (adding
    a static neighbour and default route through the bridge's host mac and confirming direct egress still fails), and
    `probeReach` / `probeOnline` (surfacing docker `FORWARD` / `ufw` bridge hints on failure).
  - egress is enforced outside the instance, so `sudo: true` cannot bypass it.

## cleanup

lxd participates in the unified lease-based `pats clean` (`sandbox-seams.md`). the first server object a run creates
is an empty acl marker `pats-run-<token>` holding `user.pats.lease=<unix>`, renewed every 2m (30s wake loop) and
stale after 10m. run resources carry `user.pats.created` for judging runs whose marker is gone.

for dead runs' private image aliases (`pats-img-<hash>-<token>`), `pats clean` removes the alias when another alias
also points to the image; an image left under only a run-private alias (e.g. a build that died between publish and
claim, or an image whose shared alias was re-pointed by `pats init --force` while a pin elsewhere may still reference
it) is removed only once unused for 30 days (`unusedFor`, using `last_used_at` or `uploaded_at` if never used).

because the run writes the lease on its own clock and a cleaner reads it on the cleaner's clock, a cleaner running
more than ~7.5 minutes fast can misjudge a live run (`fizz/lxd_lease.fizz`, accepted so `pats clean` never blocks).
operation-aware instance deletion (`fizz/lxd_delete.fizz`, `lxd-retry.md`) handles both lxd 5 (`resources`) and
lxd 6 (`metadata.entity_url`) operation payloads.

## metadata and limits

`metadata.json` records `driver: "lxd"`, `sudo`, `egress.enforced: true`, `nested` (when configured), and:

```json
"lxd": {"remote": "...", "instance_type": "container", "image_fingerprint": "...", "server_version": "..."}
```

current limits: no local idmapped bind-mount fast path (all remotes use tar sync), no `artifacts:` pull filter, no
warm vm pool across pairs, and canonical lxd only (no `incus` cli).
