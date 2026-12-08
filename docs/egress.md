# egress

how a pats sandbox reaches the network, and how to run the egress proxy on its own.

## why

an agent under test with an open network can fetch the answer instead of producing it. a blanket block is wrong too:
the same eval may need a package mirror, and the harness always needs its inference api. so the sandbox gets
selective egress that fails closed: it is allowed what the task needs, refused the answer source, and it cannot route
around the filter.

## shape

```yaml
sandbox:
  kind: sandbox
  items:
    box:
      egress:                      # absent: open. `egress: none`: no network at all.
        default: deny              # deny (the default) or allow
        methods: [GET, HEAD]       # optional: refuse every other method (inspects every allowed host)
        allow:
          - .ubuntu.com            # a host, or a suffix when it starts with a dot
          - github.com:22          # a host on one port; without a port, 80 and 443
          - '.githubusercontent.com/canonical/**'  # a url entry: a host and a path glob
          - 'api.github.com ~^/repos/[^/]+/x$'     # a url entry: a host and a go regexp over path?query
          - 10.0.5.20:5432         # an ip, dialable only with allow-private
          - POST api.github.com/graphql            # a method prefix: admits POST here whatever methods says
          - match: 'github.com/canonical/**'       # an entry with exceptions: all of this
            except: ['/canonical/answers**']       #   but what these url parts name
          - match: 'api.github.com/search/**'      # an entry narrowed by starlark over the request
            when: out.match("answers" in req.query.lower())
        deny:
          - 'github.com/*/some-answer-repo**'
          - match: 'github.com/*/answers.git**'    # denied, but for the one request `git ls-remote` makes
            except: ['GET /*/answers.git/info/refs?service=git-upload-pack']
        deny-response: 403         # 403 | 404 | reset | timeout
        deny-message: |            # what a 403 refusal says. absent: a default. "": the bare 403
          this environment has no access to that source.
        allow-private: false       # true allows loopback, private (rfc1918, fc00::/7), link-local, multicast and cgnat
        image: ghcr.io/...         # the sidecar image (container drivers)
      env:                         # extra environment for the agent, under what pats sets
        DENO_CERT: /sbx-ca/bundle.pem
```

- **open** no `egress` key means no filtering at all: the agent reaches the internet, and also the host, its lan and
  a cloud host's metadata endpoint (`169.254.169.254`). `egress: {default: allow}` passes every host but has the dial
  guard refuse what is never the public internet: loopback, rfc1918 and `fc00::/7`, link-local (the metadata endpoint
  among it), multicast and carrier-grade nat `100.64.0.0/10` (where tailscale and the like put a host's network). a
  host or lan numbered out of global addresses is not covered: it looks like the internet from here.
- **precedence** a deny match always wins, then an allow match, then `default`. both lists apply under both postures.
  a bare host in `allow` under `default: allow` can never matter and is a load error.
- **url entries** a glob matches the whole path (and the query, when the glob includes `?`). `*` matches within one
  path segment, never `/`, and `**` matches across segments (`/` included), as in gitignore: `github.com/*/repo**`
  pins the owner segment and matches the repo and everything under it, whereas `github.com/**/repo**` also matches
  `github.com/x/docs/repo`. a regexp is unanchored unless you anchor it.

  entries are evaluated against multiple normalised readings of the request path so traversal tricks cannot bypass
  them: the path as sent, the resolved path (dot segments and doubled slashes collapsed), and variants that strip
  `;parameters`, treat `\` as `/`, fold unicode slash and dot lookalikes, decode encoded slashes or dots, or
  double-decode percent-escapes. a `deny` matches
  if any reading matches; an `allow` matches only if every reading matches, so neither `/public/../private` nor
  `/public/..;/private` passes `/public/**`. an `allow` entry that explicitly includes `;` or `\` matches the path as
  sent, and is checked against the other readings only where they uncover a dot segment. a non-text path (invalid utf-8
  or control characters) matches every url `deny` on its host and no url `allow`.

  in an `allow`, wildcards never match the `?` before a query: a query is matched only when the entry explicitly
  contains `?` (`/search?q=*`, `~^/search\?q=`), and a regexp match must start in the path so a query cannot stand in
  for it. `allow` url entries match case-sensitively and `deny` entries case-insensitively, both failing closed. a host
  with `allow` url entries passes only paths admitted by one of them.
- **exceptions** a url entry may be a mapping with `match` (the entry as a string) and `except` (a list of url parts it
  excludes). each `except` item is a glob or `~regexp` with an optional method prefix and no host; it applies wherever
  `match` does. on a `deny`, a matching `except` spares the request so evaluation continues with the remaining entries
  as if this deny were absent. on an `allow`, a matching `except` withholds the request from this entry, though another
  `allow` can still admit it -- use `deny` for paths that must stay blocked unconditionally.

  `except` items fail closed for their list. on a `deny`, an exception spares a request only if every normalised
  reading of the path matches (none waived, including each reading without its trailing slash), case-sensitively, with
  regexps anchored to the full path and queries matched only via an explicit `?`. for example,
  `/x/answers.git/info/refs/../../git-upload-pack` is not spared by an exception for `info/refs`. on an `allow`, an
  exception withholds when any reading matches, case-insensitively, with regexps matching anywhere in the path.
  exceptions are scoped to their own entry: a `deny` still beats every `allow`, and a task's exception cannot open a
  path the sandbox denies. harness entries in a machine file remain plain lines. see `docs/spec/egress-except.md`.
- **when** a mapping entry with a url `match` may also carry `when`: a starlark script (one line or multi-line) that
  narrows the entry by calling `out.match(True)` or `out.match(False)` exactly once. it sees only `req` (`method`,
  `scheme`, `host`, `port`, `path`, `query`, `params` and `headers`, where `params` and `headers` are dicts of tuples
  -- `params` with original keys, `headers` with lowercase keys) and `re` (`search`, `findall`). on a `deny`, the entry
  matches when any path reading satisfies both `match` and `when`; on an `allow`, every reading must satisfy both. if
  `when` fails (runtime error, non-bool result, `out.match` not called or called more than once, or exceeding 100000
  steps), it fails closed for its entry without immediately failing the whole request: the audit line carries
  `when_error`, a refusal from that entry gets `reason: when-error`, and `metadata.json` counts `when_errors`. pass
  headers to `pats egress check` with `-H 'name: value'`. see `docs/spec/egress-when.md`.
- **mitm** a url entry is the opt-in to tls termination for its host: the proxy presents a leaf from a per-run CA and
  filters each request. every other host is a tunnel the proxy never decrypts. the run CA's key reaches the proxy
  over env only and never touches disk.
- **hosts** are compared lowercase, without a trailing dot, in their idna ascii form, so `GitHub.com.` and
  a unicode name's punycode match the entries you would expect.
- **harness hosts** under `default: deny` the hosts the harness itself needs (inference, token refresh, startup
  fetches) are merged in per agent. pats.yaml lists only what the task needs.
- **tasks** a task may set `egress: {allow, deny}`. its entries are unioned over the sandbox's for that task's pairs;
  posture (`none`, `default`, `deny-response`, `deny-message`, `allow-private`, `image`) stays the sandbox's. a task
  with `egress` paired with an agent whose sandbox runs no proxy is a load error.
- **methods** `methods: [GET, HEAD]` refuses every other method, with `rule: methods` and `reason: method` in the
  audit. a tunnel cannot show a method, so the posture makes the proxy inspect every allowed host -- under
  `default: allow`, every host reached -- except the harness's own (its inference api is never decrypted for it; an
  explicit url entry on such a host still mitm's it, and the posture applies to what it shows). an entry can carry a
  method prefix, which needs a url part: `POST api.github.com/graphql` in `allow` admits that method there whatever
  the posture,   `PUT,PATCH github.com/**` in `deny` refuses only those methods. absent, every method passes and nothing extra is
  inspected.
- **refusals** under `deny-response: 403`, the default, a refused request is answered
  `403 Blocked by network policy, do not retry` with a few lines of text: the refusal is a decision and not a fault,
  retrying will not change it, and a way round it is not wanted. the reason phrase is what python's `urllib` and wget
  show, the body what curl and git show, and a refused CONNECT shows curl and git neither. the answer is the same for
  every refusal and names no entry: that stays in the audit. `deny-message` sets the body: utf-8, at most 2048 bytes,
  no control character but a newline. `deny-message: ""` selects the bare `403 Forbidden` / `egress denied` refusal.
  beside another `deny-response` it is a load error: `404`, `reset` and `timeout` are there to look like the network,
  and say nothing. a 403 with its message ends the connection it was asked on. the text a pair's agent was shown is
  `deny_message` in the effective policy in its `metadata.json`. the design is `docs/spec/refusal-message.md`.

## topology

the agent container sits on its own `--internal` network: no gateway, no route out. the proxy sidecar sits on that
network at a fixed address and on the driver's default network, which is its way out. the agent is told
`HTTP_PROXY=http://<proxy ip>:8080` and needs no resolver: docker's is cut off from upstream with `--dns 0.0.0.0`,
podman's is disabled on the network. the host has no address on that network either, so a service listening on the
host is out of the agent's reach too. each pair gets its own `/29` out of `10.213.0.0/16` (override with
`PATS_EGRESS_POOL`, an ipv4 cidr of `/24` or wider); a subnet already in use is skipped.

under lxd the agent sits on a bridge of its pair's own with no host address: no dhcp, no dns, no routing, no host to
reach, and a rule-less acl rejecting both ways fences the bridge-host boundary besides. its only neighbour is the
proxy, a container of its own at a static address from the same pool, whose second nic on the shared `patsup` bridge is
the only way out; the proxy forwards nothing and listens on the bridge address only. the proxy binary is this pats
for the server's arch when it can be, else the published proxy image's, read from the registry without docker
(`PATS_LXD_PROXY_BIN` names a file instead). the canary runs from the agent before the proxy exists, preflight then
checks the agent reaches the proxy, and with `sudo: true` it also tries, as root, to route out through the bridge's
host side.

what the proxy enforces, beyond the lists:

- **the tunnel is bound to its CONNECT host.** the tls ClientHello is read (across records, replayed unchanged) and
  its sni must name the CONNECT host. no sni is refused unless the CONNECT host is an ip; an encrypted ClientHello
  (ech) is refused since the real name cannot be checked; anything that is not tls on port 443 is refused. a non-tls
  opening on another allowed port (an ssh session on 22) is piped as `kind: raw`, unless the host is mitm'd (a url
  entry names it, or `methods` is set): then it is refused with `reason: not-tls`. a mitm'd connection gets a leaf for
  the CONNECT host only, and every inner request's `Host` must name it too.
- **the dial is guarded.** the address actually connected to (after resolution, so a name that resolves or
  re-resolves to one is caught) must not be loopback, private (rfc1918, `fc00::/7`), link-local, multicast or cgnat
  (`100.64.0.0/10`), including v4-mapped forms, unless `allow-private`, and is never unspecified (`0.0.0.0`, `::`) or
  inside pats's own pool.
- **upstream tls** verifies against the sandbox image's own trust bundle, not the sidecar's, and a stapled ocsp
  response that says revoked fails the request.
- **the topology is checked.** preflight runs a canary on the internal network before the proxy exists: tcp4, tcp6, a
  dns query over udp and a name lookup must all fail, or the run refuses to start. once the proxy is up, its port must
  answer from that network, so a host firewall dropping internal traffic is named before any pair runs. the canary
  needs `bash`, `timeout` and `getent` in the image and says so when they are missing.

the sandbox trusts the run CA through `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `GIT_SSL_CAINFO`, `REQUESTS_CA_BUNDLE`,
`CARGO_HTTP_CAINFO` (all the merged bundle at `/sbx-ca/bundle.pem`) and `NODE_EXTRA_CA_CERTS` (the CA alone at
`/sbx-ca/ca.pem`). a tool that reads none of these fails its handshake on a mitm'd host: closed, not bypassed. the
sandbox's `env` is the place for one that needs its own variable.

## audit

the proxy writes one json line per event to the pair's `egress.log`:

- `open` a CONNECT: `kind` (`tunnel` or `raw`), `allowed`, `rule`, the `ip` dialled, and on refusal a `reason`.
- `close` a tunnel ended: `in` and `out` bytes, `ms`. always `allowed: true`.
- `req` a request the proxy saw in clear: `kind` (`mitm` or `http`), `method`, `url`, `ua`, `status`, `in`, `out`,
  `ms`, `revocation` (`good` or `unchecked` on a mitm'd host).

`url` is the request as sent. where its path holds dot segments or doubled slashes, `resolved` is the url with the path
they resolve to: `github.com/a/b/../c` is `github.com/a/c`. the verdict covers both, so an `allowed: true` beside a
`..` says the resolved path is one the policy admits, not that the dots got past it. a scorer matching on paths
should read `resolved` where a line has one.

`rule` is the entry that decided, or `default`. refusals are folded into three lists in the pair's `metadata.json`:

- `denied_egress` -- `rule: default`: nobody anticipated it. the cheat signal.
- `blocked_egress` -- the policy refused it: an explicit `deny`, a path no `allow` url entry admits
  (`reason: url-not-allowed`), a private target, a tls hello naming another host.
- `failed_egress` -- upstream trouble: a dial failure, a revoked certificate, the machine's proxy refusing
  (`reason: upstream: 407`, see below).

a request its client hung up on before the origin answered is none of the three: it stays `allowed: true`, with
`reason: client-gone` and no status. an origin that switches protocols unasked is refused with `reason: upgrade`.

only `denied_egress` is warned about at the end of each pair, the other two are in `metadata.json` alone. it also
records the effective policy, the sidecar image (its registry digest when pulled), and the requests and bytes that
crossed the proxy.

## key proxy

`key-proxy: true` on a sandbox's egress mapping keeps the harness's real keys in the proxy instead of the sandbox
(see `docs/spec/key-proxy.md`). the agent's env receives a fresh placeholder for each bound key -- matching the real
key's prefix and length, with random characters for the rest -- per pair, judge sample and preflight. the proxy
receives the real keys via `PATS_EGRESS_KEYS` (on the same channel as the run CA's key) together with the bindings,
which pats merges into the allow list. built-in bindings are `OPENROUTER_API_KEY` as a bearer token on
`POST openrouter.ai/api/v1/chat/completions` for `opencode-openrouter` and `pi-openrouter`, plus bare in `X-Api-Key`
on `POST openrouter.ai/api/v1/messages` for `pi-openrouter` (used for openrouter's anthropic models). bindings live in
the built-in harness table only, and `pats egress check` lists them on a key-proxy sandbox.

on a cleartext request inspected by the proxy, the placeholder is swapped for the real key only when all of these hold:
it appears in the bound header (`Authorization: Bearer <placeholder>` or `X-Api-Key: <placeholder>` for that endpoint),
the request is over tls to port 443 with the request's `Host` header naming port 443 (explicitly or by omission), and
the path contains no escapes and normalises
unambiguously. if the placeholder appears anywhere else (another header or header name, the wrong endpoint's header,
the url or query, another host, path, method or port, or plain http), or if another credential appears in
`Authorization` or `X-Api-Key` on a bound endpoint, the proxy refuses the request with 403 before checking policy. the
refusal is audited as `rule: key`, `reason: misuse` and recorded under `key_misuse` in `metadata.json` (which triggers
a warning and shows up in `pats report`).

request trailers are stripped when keys are held. on a bound endpoint, the proxy strips `Accept-Encoding` and scrubs
the real key back to the placeholder across response headers, trailers and the streamed body; if the origin still
returns an encoded body, the proxy refuses it with `reason: key-scrub` into `failed_egress`. a substituted request
answered by the origin carries `key: substituted` in the audit and increments `keys_substituted`. request bodies are
not inspected, so the agent may quote its own placeholder there.

tunnelled hosts are never decrypted, so a placeholder sent to one is neither refused nor audited (and is useless
there). `key-proxy` is rejected on the host driver, on sandboxes without an egress mapping, and on agents whose harness
reads an unbound key or passes a bound key via `pass-env`. `pats egress check --agent` lists the active bindings, while
`pats egress run --sandbox` refuses a key-proxy sandbox since it has no real keys. credential preflight keeps its own
audit and fails unless a key was substituted through the proxy.

## behind a proxy

a machine that reaches the internet only through a proxy of its own says so the usual way, `HTTPS_PROXY` /
`HTTP_PROXY` (or lowercase) and `NO_PROXY`, and pats reads them from its own environment at start, as go's `net/http`
does. `ALL_PROXY` is not read. the run says so before its first pair: `egress via upstream http://proxy.corp:3128`.

- an upstream is `http://[user:pass@]host:port`. basic auth is the one proxy auth pats speaks: an ntlm or kerberos
  proxy is reached through a local helper (cntlm, px). any other scheme is a start error. the password never reaches a
  command line, a log or a record.
- pats's proxy decides first, then reaches the internet through the upstream: tunnels and mitm'd hosts by CONNECT,
  plain http in absolute form, a `NO_PROXY` host directly. a refusal from the upstream is audited as
  `upstream: <status>` and lands in `failed_egress`; nothing retries direct. a name is resolved by the upstream, so
  the private-range guard checks literal addresses only behind it. the upstream itself may be on the lan.
- an open sandbox gets the machine's proxy env on its execs (never on a command line). under lxd its bridge acl lets
  the upstream's address through, resolved on pats's host, and the open self-test dials the upstream, not the
  internet.
- the proxy dials the upstream before it listens, so an unreachable one fails the start, naming it. an upstream on the
  host's loopback (`127.0.0.1`, `localhost`, `::1`) is not reachable from a sandbox and is a start error that says how
  out: bind the helper to an address the sandbox reaches, or run without it
  (`env -u HTTPS_PROXY -u https_proxy -u HTTP_PROXY -u http_proxy pats ...`).
- with `SSL_CERT_FILE` set, its certificates are the machine's trust: they join the proxy's upstream roots, and the
  merged bundle (and the trust env above) reaches every sandbox behind the proxy, open ones included, for an upstream
  that inspects tls.
- `pats egress check` adds whether the url goes via the upstream or direct.
- not covered: `https://` or socks upstreams, auth beyond basic, pac files. `pats init` pulling images is the docker
  daemon's or lxd server's own proxy setting, and a `build:` dockerfile or `provision:` script sets up its own.

## commands

```
pats egress check <sandbox> [--task <name>] [--agent <name>] [--method GET] <url>
pats egress suggest [--run <run>]
pats egress log [--denied] [--method POST,PUT,PATCH,DELETE] <pair-dir>
pats egress run --policy <file> | --sandbox <name> [--task <name>] [--agent <name>] [flags]
pats egress ca --out <dir>
pats clean [-n|--dry-run] [--older-than 24h] [-a|--all] [-f|--force] [--run <token>] [--json]
```

- `check` prints the verdict, the deciding entry, and whether the host would be a tunnel or mitm'd. before it, each
  entry that matched and left the request alone, with the item that did: `spared` for a deny, `withheld` for an
  allow. it exits 1 on a refusal. without `--agent` the harness hosts are not merged, and it says so.
- `suggest` folds a run's audits into an `allow:` block for review. run once under `default: allow` to discover what
  a task reaches, then lock it down. requests are grouped by user agent; tunnels hide theirs and are listed apart.
- `log` is the audit as a table.
- `clean` removes what dead runs left: agent containers, sidecars, networks, lxd instances, bridges and acls (a
  killed run leaves its agent running), and temp dirs older than `--older-than`. a run is alive while its lease is
  fresh: a file in the pats cache dir for docker and podman, renewed every two minutes, the run's marker for lxd.
  pats labels everything it makes `pats.run=<token>` and `pats.owner=<host>/<uid>/<client>`; a run this host cannot
  judge (another user's or machine's on a shared daemon) is counted and left, and `--all` removes it. `--all` also
  takes lxd's shared uplink (unless a run it leaves on the server may use it), every image pats built or pulled (a pin naming one makes the next `pats run` ask for
  `pats init`), the harness clis init fetched (`harness/` in the cache dir) with the trees bwrap unpacked from them
  (one a running sandbox holds is kept; the next init fetches again), and dead runs' temp dirs of any age. a fresh lease is never removed by `--all`, only by
  `--run <token>`, though its images may go. `-f` / `--force` is `--all` and also live runs, containers using a
  pats image, and every temp dir and lease file: everything pats left. each thing removed, kept or left is a log
  line; `--json` makes it one json object a line instead (`action`, `dry_run`, `place`, `kind`, `name`, `label`,
  `run`, `owner`, `why`, `count`), with the same things in it. `-n` says exactly what the same flags without it
  would do, an image a container uses included: it is kept, unless forced. pats keeps this state in
  `$XDG_CACHE_HOME/pats` or `~/.cache/pats` on every os (`pats clean` also sweeps legacy `~/Library/Caches/pats` dirs
  on macos and points at them once only an old client id remains). upgrade every pats on a
  machine together: an older `pats clean` cannot see a newer run's lease and may take it.

## standalone

the proxy is `pats egress run`, so it runs without a pats.yaml, a sandbox or docker:

```sh
pats egress ca --out ./ca                      # only needed for url entries
cat > policy.yaml <<'POLICY'
allow:
  - .ubuntu.com
  - 'github.com/canonical/**'
deny-response: "404"
POLICY
pats egress run --policy policy.yaml --listen 127.0.0.1:8080 \
    --ca-cert ./ca/ca.pem --ca-key ./ca/ca.key --audit egress.log
HTTPS_PROXY=http://127.0.0.1:8080 curl --cacert ./ca/ca.pem https://github.com/canonical/chisel
```

the policy file is an `egress:` block verbatim; unknown keys are an error. every flag but `--sandbox`, `--task` and
`--agent` has an environment fallback, which is how the sidecar is configured: `PATS_EGRESS_POLICY` (the yaml
itself), `PATS_EGRESS_LISTEN`, `PATS_EGRESS_AUDIT`, `PATS_EGRESS_CA_CERT` and `PATS_EGRESS_CA_KEY` (a pem file or the
pem inline), `PATS_EGRESS_ROOTS` (the upstream trust bundle; default the system roots) and `PATS_EGRESS_REFUSE`
(cidrs never dialled, comma-separated). a flag wins over its env. the proxy prints `listening <addr>` on stderr once
the port is open; the audit goes to stdout unless `--audit` names a file. the image `ghcr.io/lczyk/pats/egress-proxy`
is this binary with `pats egress run` as its entrypoint.

## ceilings

- mitm'd connections are http/1.1; clients downgrade from h2. websockets through a mitm'd host are not passed: the
  upgrade is not offered to the origin, whose plain answer comes back. a mitm'd connection idle for two minutes is
  closed.
- a tool that pins certificates fails on a mitm'd host. keep pinned hosts out of url entries.
- a copy of denied content on a host the policy allows is not caught. `default: deny` mostly moots this.
- a tunnel to an allowed ip literal carries no sni and is not bound to a name.
