# the host driver

## purpose and limits

the host driver runs the agent as a plain process on the machine pats runs on (macos or linux), as the invoking user,
with permission prompts disabled just as in boxed drivers. it is for runs whose isolation lives outside pats
(a disposable ci runner or dedicated vm), tasks that need host access (`/dev/kvm`, a gpu, host lxd or docker), or
harness debugging.

the driver promises ordinary host execution, normal cancellation and honest metadata. it does not promise:

- **isolation.** the agent can read and modify anything the invoking user can.
- **crash cleanup.** if pats is killed, the agent and its descendants may survive; `pats clean` does not kill host
  processes.
- **hermeticity.** a fresh temp harness home isolates user harness config, but machine-wide settings, managed config
  and ancestor instruction files (such as `~/CLAUDE.md`) can still reach the agent.
- **untouched os logins.** harnesses can reach os credential stores (including the macos keychain) and use or refresh
  logins there.
- **pinned harness versions.** host clis come from `PATH`; pats records the versions it observed and warns on drift,
  but does not refuse them.
- **enforced egress.** egress policies are advisory (below).

running pats inside a pats sandbox is not supported under any driver. building with `-tags nohost` omits the host
driver (`build-tags.md`).

## configuration

```yaml
sandboxes:
  kind: sandbox
  items:
    runner:
      driver: host
      sand-not-boxed: true   # required acknowledgement of unboxed execution
      egress:                # advisory: honoured via proxy env, not enforced
        allow:
          - .ubuntu.com
```

- `sand-not-boxed: true` is required for `driver: host` (so unboxed execution is explicit in review) and is a load
  error on every other driver.
- allowed keys: `env`, `max-parallel`, `egress` (as a mapping).
- refused at load (each named): `image`, `build`, `base`, `provision`, `limits`, `sudo` (sandbox or task), `vm`,
  `remote`, `profiles`, `config`, `egress: none`, `egress.image`, `nested`, `key-proxy` (the agent runs beside the
  proxy as the same user), and `step-sandbox` naming a host sandbox (leave `step-sandbox` unset to run steps on the
  host).

## execution and paths

the host driver implements `Driver` (`sandbox-seams.md`) with traits `Unboxed`, `NoImages` and `HostCLIs`: its image
methods report none, and `Runs` lists nothing.

- **start** holds the process lease and, when `egress` is set, starts the proxy child (below). the workdir and temp
  harness home are host temp dirs under the pats cache; nothing is mounted.
- **exec** runs argv in the workdir inside its own process group via `RunGroup` (`steps.md`), killing the group on
  context cancellation and on return with bounded output draining. processes that leave the group (`setsid`, daemons)
  are out of reach. pre-start cancel returns `ErrLaunch`; post-start cancel returns exit -1 with no error (matching
  boxed drivers: deadlines time out with collect run, ctrl-c interrupts with no sync or collect). `Root` is
  unavailable; `prepare` runs as the invoking user.
- **push** and **pull** are host copies (`prepare` material lands at `<home>/.pats-prepare` and is removed before the
  agent runs). **handover** and **sync** are no-ops. **close** kills active process groups and stops/reaps the proxy;
  safe to call twice.
- **paths.** `sandbox.PathsOf(sb, workdir, home)` returns `Paths{Work, Home, Prepare}` with real host paths under
  `host` (`workdir`, `home`, and `<home>/.pats-prepare`) and fixed in-sandbox constants under boxed drivers
  (`/workspace`, `/pats-home`, `/pats-prepare`); `PATS_PROMPT_FILE` is derived from `Home`. shell wrappers pass host
  paths as quoted positional arguments so `$`, quotes and backticks in temp paths are handled safely.

## harnesses and environment

- **env.** the agent receives a freshly constructed environment rather than inheriting pats's env: harness env,
  forwarded credentials (`agent.CredEnv`), temp `HOME` (and `CODEX_HOME`), sandbox `env`, egress env, plus only
  `PATH` (with relative and empty entries stripped so pairs match preflight), `LANG`, `LC_*`, `TERM` and `TMPDIR`
  from the host. ssh agent sockets and host cloud tokens are not inherited (hygiene, not isolation).
- **credentials.** forwarded token env and credential files copied into the temp home (`agent.HostCredsFile`), as
  under every driver.
- **clis and stamps.** clis run from the cleaned `PATH`; a missing cli fails preflight with an install hint.
  `Stamps` queries host clis for their versions, records them in `metadata.json`'s `components`, and warns when they
  differ from configured defaults (`harness-images.md`, `machine-file.md`).

## advisory egress

with an `egress` mapping, a session spawns `pats egress run` as a child process on `127.0.0.1:0`, waits for its
`listening <addr>` line, and gives the agent `HTTP(S)_PROXY` (both cases) with harness hosts merged into the policy.
partial-start failures and `Close` stop and reap the child. if the proxy exits while an exec runs, the exec is
cancelled immediately and fails the pair. shutdown may drop a tunnel's last audit event.

- **tls inspection (`Policy.NeedsCA()`, i.e. url entries or `methods`).** host does not export roots from the os
  store or macos keychain, so tls inspection requires `SSL_CERT_FILE` in pats's environment pointing at a ca bundle
  the user trusts (absolutised when the driver opens). that bundle plus the run ca backs the agent's trust env
  (`SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `GIT_SSL_CAINFO`, `REQUESTS_CA_BUNDLE`, `CARGO_HTTP_CAINFO`),
  `NODE_EXTRA_CA_CERTS` points at the run ca, and the bundle alone provides the proxy's upstream roots. host-only
  policies need no ca bundle; if `SSL_CERT_FILE` is set anyway, it is still forwarded for inspecting upstream machine
  proxies. the system trust store is never modified.
- **advisory.** anything that ignores proxy env (unsetting vars, raw sockets, host docker/lxd guests) bypasses the
  proxy with no audit entry. preflight skips the fail-closed canary and logs
  `egress is advisory under the host driver`.
- **behind a machine proxy (`chained-egress.md`).** when a host sandbox sets no `egress`, pats forwards the machine's
  proxy env (`HTTP(S)_PROXY`, lowercase forms, `NO_PROXY`, and trust env when `SSL_CERT_FILE` is set) so the stripped
  environment keeps connectivity. when `egress` is set, the child proxy inherits pats's env and chains upstream.
  loopback upstreams are permitted under host.

## records and the cli

- `metadata.json` records `driver` on every pair (here `"host"`), `sand_not_boxed: true`, and `egress.enforced:
  false` (all boxed drivers record `true`).
- reports carry `egress_enforced` on single-run pairs and multi-run attempts, count `advisory_samples` on judge
  summaries, and print `egress advisory (host driver, unsandboxed; an empty denied list is not clean): ...` under the
  human table.
- `pats run` and `pats judge` warn once per selected host sandbox before the first pair:
  `sandbox "<name>" runs agents on this machine, unsandboxed (sand-not-boxed); egress is advisory`.
- `pats egress check` notes on host sandboxes that the verdict holds only for traffic through the proxy.
- `pats init` has nothing to build or pin for host sandboxes (and `usePins` skips them); `pats clean` sweeps temp
  dirs and leases only.
