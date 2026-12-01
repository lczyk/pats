# egress

how a pats sandbox reaches the network, and how to run the egress proxy on its own. the design history is in
`docs/proposals/egress-1x.md`.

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
        allow-private: false       # true lets entries name loopback, link-local and rfc1918 targets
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
- **url entries** a glob matches the whole path (and the query, when the glob names one). `*` matches within one path
  segment, never `/`, and `**` matches anything, `/` included, as gitignore reads them: `github.com/*/repo**` pins the
  owner segment and takes the repo and all below it, where `github.com/**/repo**` would also catch
  `github.com/x/docs/repo`. a `*` that should cross segments is a `**`. a regexp is unanchored unless you anchor it. a
  `..` in the request path does not dodge an entry: each is tried against the path as sent and as an origin resolves
  it (dot segments and doubled slashes gone), and against both again as an origin reads them that drops a segment's
  `;parameters`, takes a backslash for a slash, folds a slash or a dot written another way, or decodes the path
  twice. a `deny` takes the request when any of these matches, an `allow` admits it only when all do, so neither
  `/public/../private` nor `/public/..;/private` passes for `/public/**`. an `allow` that itself writes a `;` or a
  backslash means the path as sent, and is held to the other reading only where that uncovers a dot segment. a path
  that is no text (bytes that are no utf-8, a control character) is taken by every url `deny` on its host and admitted
  by no url `allow`. in an `allow` no wildcard takes the `?` before
  the query: the query is matched only through a `?` the entry spells (`/search?q=*`, `~^/search\?q=`), and a regexp's
  match has to begin in the path, so a query cannot stand in for it. an `allow` url entry matches the path
  case-sensitively, a `deny` one case-insensitively, each erring toward closed. a host with `allow` url entries passes
  only paths one of them admits.
- **exceptions** an entry may be a mapping: `match`, the entry as a line writes it, and `except`, a list of url parts
  it leaves alone. an item is a glob or a `~regexp` with an optional method prefix and no host: it applies wherever
  `match` does. `match` must be a url entry. a deny takes what its `match` takes unless an item spares it, and a
  spared request goes on to the other entries as if this one were not there. an allow admits what its `match` admits
  unless an item withholds it, and another allow may still admit that: what must be out of reach whoever allows it
  is a deny. an item is read the closed way for the list it is in. a deny's spares a request only when every reading
  of the path matches, none waived, and each without its trailing slash too: case-sensitively, a regexp anchored to
  the whole path, the query only through a `?` the item spells. so `/x/answers.git/info/refs/../../git-upload-pack`
  is not spared by an exception for `info/refs`. an allow's withholds when any reading matches, case-insensitively,
  a regexp anywhere in the path. an exception belongs to its entry: a deny still beats every allow, and a task's
  exception does not open a path the sandbox denies. a harness's entries, in a machine file, stay lines. the design
  is `docs/spec/egress-except.md`.
- **when** a mapping entry may carry `when`: a starlark script asked about the request, one line or many, which
  answers by calling `out.match(True)` or `out.match(False)` once, as a harness's `parse` says what it means by
  calling `out`. it sees `req` (`method`, `scheme`, `host`, `port`, `path`, `query`, `params` and `headers`, the last
  two dicts of tuples, `params` under its names as sent and `headers` under lower-case ones) and `re` (`search`,
  `findall`), nothing else. it narrows its entry, and needs a url `match`: a deny takes a request when one reading of
  the path satisfies both, an allow admits it when every reading does. a `when` that fails (an error, a result that is
  no bool, `out.match` not called or called twice, 100,000 steps spent) counts the closed way for where it sits and
  closes its entry, not the request: the line carries `when_error`, a refusal by that entry `reason: when-error`, and
  `metadata.json` counts `when_errors`. `pats egress check -H 'name: value'` hands it headers. the design is
  `docs/spec/egress-when.md`.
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
  the posture, `PUT,PATCH github.com/**` in `deny` refuses only those methods. absent, every method passes and nothing
  extra is inspected.

- **refusals** under `deny-response: 403`, the default, a refused request is answered
  `403 Blocked by network policy, do not retry` with a few lines of text: the refusal is a decision and not a fault,
  retrying will not change it, and a way round it is not wanted. the reason phrase is what python's `urllib` and wget
  show, the body what curl and git show, and a refused CONNECT shows curl and git neither. the answer is the same for
  every refusal and names no entry: that stays in the audit. `deny-message` sets the body: utf-8, at most 2048 bytes,
  no control character but a newline. `deny-message: ""` is the refusal of pats before 1.3, `403 Forbidden` and
  `egress denied`, for a run that must compare with an older one. beside another `deny-response` it is a load error:
  `404`, `reset` and `timeout` are there to look like the network, and say nothing. a 403 with its message ends the
  connection it was asked on. the text a pair's agent was shown is `deny_message` in the effective policy in its
  `metadata.json`. the design is `docs/spec/refusal-message.md`.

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
  re-resolves to one is caught) must not be loopback, link-local, private or v4-mapped unless `allow-private`, and is
  never unspecified (`0.0.0.0`, `::`) or inside pats' own pool.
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

`key-proxy: true` on a sandbox's egress mapping makes the proxy hold the harness's keys (`docs/spec/key-proxy.md` is
the design). the agent's env gets a placeholder in place of each key its harness binds -- the real key's prefix, then
random characters to its length -- drawn fresh for each pair, judge sample and preflight. the proxy gets the real
values beside its policy (`PATS_EGRESS_KEYS`, on the channel the run CA's key takes) and the bindings, which pats
merges into the allow list: for `opencode-openrouter` and `pi-openrouter` that is `OPENROUTER_API_KEY` on `POST
openrouter.ai/api/v1/chat/completions`, as a bearer token, and for `pi-openrouter` also on `POST
openrouter.ai/api/v1/messages`, bare in `X-Api-Key`, which is where pi sends openrouter's anthropic models. they are
set in the built-in harness table only, and `pats egress check` on a key-proxy sandbox lists them.

on a request the proxy sees in clear, the placeholder in the header its binding names (`Authorization: Bearer
<placeholder>`, or `X-Api-Key: <placeholder>` on the endpoint that takes it so) -- over tls to port 443, the request's
own `Host` naming that port, a path spelled without escapes that reads one way -- goes out with the real key. the
placeholder anywhere else (another header or header name, the other endpoint's header, the url or query, another
host, path, method or port, plain http), or another credential in `Authorization` or `X-Api-Key` on a bound endpoint,
refuses the request 403 before the policy is asked, audited `rule: key`, `reason: misuse`, and
folded into `key_misuse` in `metadata.json`, which is warned about and printed by `pats report`. a request's trailers
do not go on where keys are held. on a bound endpoint the client's `Accept-Encoding` is dropped, and the answer's
headers, trailers and streamed body have the real key written over by the placeholder; an answer still encoded is
refused, `reason: key-scrub`, into `failed_egress`. a substituted request the origin answered carries `key:
substituted`, counted in the egress record as `keys_substituted`. request bodies are not looked at: the agent can
quote its own placeholder there.

a host the proxy only tunnels shows nothing, so a placeholder sent there is neither refused nor audited -- it is
worthless there. the host driver cannot hold keys (the agent runs beside its proxy), a sandbox without an egress
mapping has no proxy to hold them, and an agent whose harness reads a key it binds nowhere, or passes a bound one
through `pass-env`, is a load error. `pats egress check --agent` names the bindings; `pats egress run --sandbox`
refuses a key-proxy sandbox, having no real values. the credential preflight keeps an audit of its own and fails
unless a key went out through the proxy.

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
  `$XDG_CACHE_HOME/pats` or `~/.cache/pats` on every os; a pats before 1.0.0-beta.8 used `~/Library/Caches/pats` on
  macos, which clean still sweeps and points at once only an old client id is left in it. upgrade every pats on a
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
