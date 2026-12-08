# chained egress

when the host reaches the internet only through an upstream proxy, pats chains its egress proxies through it and passes it to open sandboxes. pats's egress policy still runs first: behind an upstream proxy a sandbox is held to pats's rules, then to the upstream's. chaining changes the route, not the decisions.

this applies across every driver: docker, podman, lxd, bwrap and `host` (`host-driver.md`).

## environment and format

- pats reads the upstream once at start from its own environment, matching go's `net/http` (`golang.org/x/net/http/httpproxy`): `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`, uppercase first with lowercase as fallback. `ALL_PROXY` / `all_proxy` are ignored.
- there is no config key and no flag. standalone `pats egress run` reads the same environment.
- each upstream url is `http://[user:pass@]host[:port]` (a scheme-less value is taken as `http://`; an omitted port defaults to 80; no query, fragment or non-root path). basic auth is the only supported proxy auth; an ntlm or kerberos proxy requires a local helper such as cntlm or px. any other scheme (`https://`, `socks5://`) fails start immediately rather than dialling directly.
- credentials in upstream urls are redacted (`url.URL.Redacted()`) in every log line, status line and error message.
- at start, before the first pair, `pats run` prints `egress via upstream <redacted>` (noting `(https only)`, `(http only)` or `, http via <redacted>` when the two differ). `pats egress check` appends whether the target goes `via upstream <redacted>` or `direct, not via the upstream`.

## routing

per destination, the proxy chooses between the upstream and a direct dial using the same `httpproxy` rules (`NO_PROXY` matches and schemes with no configured upstream dial directly):

- **tunnels and tls inspection**: the proxy opens a tcp connection to the https upstream and sends `CONNECT host:port` (with `Proxy-Authorization` when credentials are set), bounded by a 30s timeout. a 2xx hands the connection to the tunnel splice, sni binding check or mitm upstream transport unchanged. any other status or dial error fails the connection with no direct fallback, audited as `reason: upstream: <status>` (or `upstream: dial`) and counted in `failed_egress` alongside `dial` and `revoked`.
- **plain http**: forwarded to the http upstream in absolute-uri form rather than `CONNECT` (many proxies refuse `CONNECT` to port 80). a `407` from the upstream is audited as `reason: upstream: 407` (`502` to the client), not relayed as an origin response.
- **dial guard**: the guard still checks literal destination ip addresses and every direct (`NO_PROXY`) dial. proxied hostnames are resolved by the upstream, so destination ip checks for those belong to the upstream. the upstream's own address is exempt from the guard so a lan proxy works.

## delivery and reachability

- **proxy processes**: docker, podman and lxd pass the upstream internally via `PATS_EGRESS_UPSTREAM_HTTPS`, `PATS_EGRESS_UPSTREAM_HTTP` and `PATS_EGRESS_NO_PROXY` so image or engine proxy settings cannot interfere -- docker and podman via `-e NAME` with values in the cli's own environment (never argv), and lxd over exec stdin (`envScript`). `bwrap` and `host` run the proxy as a local child process (`startProxyChild`) inheriting pats's own standard `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` environment variables.
- **open sandboxes**: a sandbox with no `egress` block (not `egress: none`) receives `HTTP_PROXY`, `HTTPS_PROXY`, their lowercase forms, `NO_PROXY` and `no_proxy` on every exec, delivered via stdin env rather than argv (omitted from lxd file-transfer execs, which pass `--env` on argv). under lxd, the open bridge acl carves out the upstream's addresses (literal, or resolved on pats's host at start) from its private-range reject rule.
- **suppressing engine defaults**: podman containers start with `--http-proxy=false` so podman does not inject the host's proxy env (including `NO_PROXY`) into policy sandboxes. docker containers explicitly clear proxy variables at creation so `~/.docker/config.json` proxy blocks do not leak beside pats's env.
- **loopback check**: an upstream on host loopback (`localhost`, `*.localhost`, or a loopback ip) is rejected at start under docker, podman and lxd, naming the upstream and instructing the user to bind the helper to a reachable address or unset the proxy variables (`env -u HTTPS_PROXY ...`). `bwrap` and `host` permit loopback upstreams because their open sandboxes and host-side proxies share the host's loopback.
- **reachability check**: before printing `listening`, a chained proxy tcp-dials every distinct upstream's `host:port` (retrying every 250ms up to 10s). failure aborts start naming the upstream. for open sandboxes during preflight self-test, the open-network probe dials the upstream's `host:port` from inside the sandbox instead of probing a direct internet route. this verifies a tcp route only; bad credentials or upstream policy denials surface on first use as `upstream: <status>`.

## trust

when running behind a proxy with `SSL_CERT_FILE` set, pats validates the pem certificates in that file at start and adds them to:

- the proxy's upstream root pool.
- every sandbox's merged trust bundle (image roots + run CA if inspecting + `SSL_CERT_FILE`), including open sandboxes and hosts-only policies that would otherwise receive no bundle, because a tls-terminating upstream presents its own CA on every host. under `host`, open sandboxes and hosts-only (non-inspecting) policies point their trust env directly at `SSL_CERT_FILE` (resolved to an absolute path); only policies needing a CA merge a bundle.

without `SSL_CERT_FILE`, tls verification uses default roots only.

## boundaries and limits

- `pats init` image pulls use the docker daemon's or lxd server's own proxy settings. `build:` dockerfiles and `provision:` scripts receive neither the machine's proxy env nor its trust bundle from pats.
- pats's own host fetches (openrouter model check, registry checks) use go's default transport, which reads the same env; lxd remote checks follow `lxc`'s own proxy settings.
- only `http://` upstreams with optional basic auth are supported (no `https://`, socks, ntlm/kerberos or pac files).
- proxied hostnames are not resolved locally for dial-guard checks, and the upstream url is not recorded in `metadata.json`.
- under remote lxd, if the remote resolves an upstream hostname to a different address than pats's host did when building the open bridge acl, the open self-test fails naming the upstream.
