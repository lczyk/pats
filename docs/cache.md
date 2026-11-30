# cache

a run's cache: a caching forward proxy pats starts for each place a run uses, shared by the sandboxes there. a
response one pair fetched is served to the next pair that asks for it. the design is `docs/spec/cache-proxy.md`,
which says what of it is built.

## shape

```yaml
sandbox:
  kind: sandbox
  items:
    rock-lxd:
      driver: lxd
      cache:                       # what may be kept for this sandbox's pairs
        - archive.ubuntu.com       # a host: its plain http
        - .ubuntu.com              # a suffix
        - match: ports.ubuntu.com
          key: out.key(req.host + req.path)  # name the object yourself: a starlark script
```

- **entries** are hosts, as an egress `allow` writes them: a host, a `.suffix`, an optional port (without one, 80
  and 443). a mapping takes `match` and `key`.
- **plain http only.** the cache reads a listed host's plain http and keeps what it may. https is a tunnel it
  copies and does not read, so an entry has no path: one that writes a path is a load error. the cache terminated
  tls for a while and no longer does (`docs/spec/cache-real-runs.md` says why).
- **`key`** names the object a request is: a starlark script, one line or many, handed `req`, `re` and `out` as an
  egress `when` is, that calls `out.key(<name>)`. one that names nothing passes the request on to the next entry.
  without a `key` the key is the url.
- **a task** may set `cache:` too: its entries go before its sandbox's, for its pairs. a task with a cache on a
  sandbox with none is a load error.
- **drivers**: docker, podman and lxd. bwrap and the host driver are load errors for now.
- **an open sandbox** (no `egress`) is handed the cache as its proxy env. **a sandbox with a policy** keeps its
  egress proxy, which decides first and then reaches the internet through the cache.

## what is kept

a `GET` with no body and no `Authorization`, `Cookie`, `Origin` or user in the url, answered by a whole `200` with no
`Set-Cookie`, no `Cache-Control: no-store` and no `Vary` beyond `Accept-Encoding` and the fields below. `private` and `max-age` are not
read: an object fetched in a run stays as it is until the run ends, so every pair sees one snapshot. a `HEAD`, one
range and a conditional request are answered from a kept object. what an entry does not cover passes through as
with no cache. https is a tunnel, as it is not decrypted. a `Vary` on `Authorization`,
`Cookie` or `Origin` is moot, since a request carrying one is never served from the store.

## across runs

`pats run --cache-dir <dir>` (or `PATS_CACHE_DIR`) keeps what the cache fetched for the next run. `--no-cache` runs
with no cache at all.

- **one invocation a directory.** pats takes a lock on `<dir>/lock` before any cache starts and holds it to the end.
  another pats on the same directory is refused: `another pats command is using <dir> (lock held)`. a cache of a
  killed pats that still runs refuses the next invocation's caches until it is stopped.
- **an earlier run's object is checked** the first time this run asks for it: a conditional request to the url it
  was fetched from, with its `ETag` and `Last-Modified`. a `304` serves it (`checked`), a `200` replaces it
  (`replaced`), a `404` or `410` takes it away. an origin out of reach fails the request: nothing stale is served.
  an object with no validator, or asked for by another url under a `key`, is fetched again.
- **one fetch a key**, across two places' caches on one directory too: a lock per key under `tmp/`. a place whose
  mount carries no lock to the other's is a start error.
- **drivers.** docker and podman bind the directory. lxd needs the server on this machine, and binds it as a disk
  device with `shift=true`. a remote server is a start error. the cache runs as you, so what it writes is yours.
- **the directory is yours.** nothing is evicted and `pats clean` leaves it alone: remove it to empty it. the run's
  closing lines say how much it holds.

## the record

- **`cache.log`** in the run dir: one json line per request an entry covered: `ts`, `pair`, `method`, `url`, `key`,
  `result` (`hit`, `miss`, `shared`, `checked`, `replaced`, `bypass`, `failed`, `cut`), `reason`, `status`, `bytes`, `ms`, and for one
  answered from an object `stored` and `fetch_ms`, how long its first fetch took. `fetch_ms` in place of `ms` is
  about what the request would have taken with no cache. a `failed` line, and the `disk-full` one whose write
  stopped the storing, carry `error`: what the origin's or the store's trouble said.
- **a pair's `metadata.json`** gets a `cache` record: the count of each result, the bytes served from the cache and
  the bytes fetched.

## the cache itself

the cache runs from the egress proxy's image, `pats cache run`, which `pats init` pins for a sandbox with a cache
list as it does for one with an egress policy. it runs as the user, refuses pats's egress pool, and dials what the
sandbox could reach itself: private targets for an open docker or podman sandbox, none for an open lxd one (its
bridge refuses them) or a policy one without `allow-private`.

```
pats cache run --policy cache.yaml --listen 127.0.0.1:8081   # a cache: list, verbatim: one scope, no token
```
