# cache kinds: a cache that knows what it keeps

status: proposed, built on a spike branch. extends `cache-proxy.md` (the run's cache, its store, its scopes) and
`cache-real-runs.md` (what real runs showed), and takes its shape from `harness-registry.md` and
`harness-parse.md`: a table of entries in the machine file, the builtins in the defaults pats embeds, each entry's
knowledge in starlark scripts.

## problem

the cache keeps blobs by url and knows nothing of what they are. real runs showed what that costs:

- **every object of an earlier run costs a request.** a warm run still checks each object with its origin, so a
  run of small objects (cargo, go, npm) gains bytes and almost no time, and a run with its origin down fails.
- **one file, many urls.** `archive.ubuntu.com`, `ports.ubuntu.com`, the regional mirrors and `deb.debian.org`
  serve the same `pool/` paths. a github release asset and a snap are behind signed urls that change each time.
- **the fixed rules misfire on public origins.** a cdn's `Set-Cookie` on every answer (the ubuntu archive's since
  november 2026, npm's, maven's) kept them out entirely. a `Vary: Accept` on an index keeps it out unless an entry
  names the header in its key.
- **a `cache:` list is the config author's homework.** every project that wants the archive cached writes the
  same hosts, and every project that wants pypi writes the same `key` and `store`.

a generic caching proxy (squid, apt-cacher-ng as the machine proxy) gets most of the bytes for less code. what it
cannot do is know that `pool/main/h/hello/hello_2.10-3_amd64.deb` names those bytes forever, and so serve it with no
request at all, verified against the index that listed it. that knowledge is per ecosystem, it changes as the
ecosystems do, and users have ecosystems pats does not know. so it belongs in a table, as harnesses are.

## proposal

### a table of cache kinds

the machine file (`machine-file.md`) gains a `caches` table. each entry is a cache kind: what an ecosystem's
hosts are and how its urls are read. the builtins are entries of the defaults. a machine file adds kinds or
changes a builtin's keys, as it does a harness's, with the same layering and the same `pats machine` print.

```yaml
caches:
  deb:
    hosts:                         # the egress entry grammar; a url entry terminates its host's tls
      - 'archive.ubuntu.com/**'
      - '.archive.ubuntu.com/**'
      - 'deb.debian.org/**'
    request: |                     # asked about every request a host covers
      root = req.path.split("/")[1]          # ubuntu, ubuntu-ports, debian: one archive each
      i = req.path.find("/pool/")
      if req.query:
          pass                                # a query is the asker's: an object under its url
      elif i >= 0:
          out.object(root + " " + req.path[i + 1:], fixed = True)
      elif "/by-hash/SHA256/" in req.path:
          h = req.path.rsplit("/", 1)[1]
          out.object("by-hash " + h, fixed = True, digest = "sha256:" + h, index = "/binary-" in req.path)
      elif "/binary-" in req.path and re.search(r"/Packages(\.(gz|xz|bz2))?$", req.path):
          out.object(req.host + req.path, index = True)
    index: |                       # run over each line of an object a request marked index
      if line.startswith("Filename: "):
          state["file"] = line[len("Filename: "):]
      elif line.startswith("SHA256: ") and "file" in state:
          out.digest(index.root + " " + state.pop("file"), "sha256:" + line[len("SHA256: "):])
```

- **`hosts`** is a list in the egress entry grammar (`docs/egress.md`): a host, a `.suffix`, a port, and url
  entries (`host/path/**`), which terminate the host's tls as a url entry of `cache-proxy.md` does. a kind with no
  url entry reads plain http only.
- **`request`** is starlark handed `req`, `re` and `out`, as a `key` is, and asked about every request a kind's
  host covers. it says what the request is:
  - `out.object(name, fixed = False, digest = None, index = False)`: an object, kept under `name`. two urls that
    name one object share it, on any host of the kind. `fixed` says the name is for one set of bytes forever.
    `digest` is what those bytes hash to (`sha256:`, `sha512:`, `blake2b_256:` and hex, or `sha512-` and base64 as
    npm writes it). `index` says the object lists other objects' digests, and is run through `index` once stored.
  - `out.skip()`: not the cache's: passed to its origin, with no line.
  - no call: an object under its url, not fixed, as a `cache:` host entry keeps one today.
  - a failure (an error, two calls, a name that is no string): the request passes by, `bypass/kind-error`.
- **`response`**, optional, is starlark handed `req`, `resp`, `re` and `out`, asked once a whole `200`'s head is
  in. `out.store(bool)` overrides the rules for what is kept, as `store` did (`cache-real-runs.md`), and
  `out.strip(header)` drops a header from what is stored, never from what the first asker gets. no call: the rules.
  `strip` refuses the headers that say what the bytes are or how they came (`Content-Type`, `Content-Encoding`,
  `Content-Length`, `ETag`, `Last-Modified`, `Vary`), and a `Set-Cookie` is never stored whatever the script says.
- **`credentials`**, optional, names more request headers that carry a credential for the kind's hosts
  (`X-Api-Key`, `Private-Token`): a request with one passes by, as one with `Authorization` does.
- **after `request`**: `out.skip()` ends the walk, and the request goes to its origin. no call takes the request
  as an object under its url. an error ends the walk, `bypass/kind-error`. a kind never says "not this one": a host
  a kind lists is that kind's.
- **`index`**, optional, is starlark run once for each line of an object `request` marked `index`, after it is
  stored and decompressed (gzip, xz, bzip2 and zstd, by their magic). it is handed `line`, `state` (a dict that
  lives for the object's lines), `index` (`index.host`, `index.path`, and `index.root`, the path's first segment),
  `json` and `out`, whose one call is `out.digest(name, digest)`: the object named `name` should hash to `digest`.
  a line that fails is counted and skipped: each digest stands alone, so the ones before and after it are learned,
  and the count goes on the index's line in `cache.log`. a json index (an npm packument, a crates index line) is
  one json document a line, as those registries write them.
- **every script of a request** spends from the request's one step budget (`egress-when.md`), `index` from one of
  its own per object, ten million steps.

### names

- **an object's name is the kind's.** the store keys an object by its kind, a hash of the kind's resolved entry (its
  `hosts` and scripts, as this machine and project lay them), the scope's reach (`cache-proxy.md`) and the name its
  `request` gave. two kinds never share an object, a kind whose hosts change does not serve what it kept under the
  old ones, and a pair is never served what it could not have reached itself.
- **folding is within a kind's hosts.** every host of a kind is taken to serve the same bytes under a name: that is
  what listing them together says. the builtins name an archive by its root (`ubuntu`, `ubuntu-ports`, `debian`),
  so ubuntu's and debian's `pool/` never meet.
- **a query is the asker's.** the builtins name a fixed object only from a path with no query, but where the query
  is a signature (`github`, `snap`) and is dropped on purpose.
- **a name** is a string of 1 to 1024 bytes, compared as bytes, as a `key`'s is.
- **a kind's hosts are one trust domain.** folding takes any host of a kind for any other. a mirror that may not be
  trusted with another's names goes in a kind of its own.

### the rules for a kind's hosts

listing a host, by a kind or a `cache:` entry, says it serves public files. so of an answer's headers only these
keep it out: a status other than `200`, a trailer, a body cut short, and a `Vary` beyond `Accept-Encoding` (and the
moot `Authorization`, `Cookie` and `Origin`). a `Set-Cookie` goes to the request that fetched the answer and is not
stored. `no-store`, `private` and `max-age` are not read. a request with a credential, an `Origin` or a body still
passes by before any of this. a kind's `response` may refuse what these keep, or keep past a `Vary` it names in its
object's name.

### fixed objects

- **within a run** nothing changes: every object is served as it is once in the store.
- **across runs** (`--cache-dir`) an object marked `fixed` that an earlier run stored, and that was verified, is
  served with no request to its origin: result `kept`. one not fixed, or fixed and never verified, is checked as
  now (`checked`, `replaced`). so `fixed` alone buys nothing across runs: a digest is what buys the request, and a
  kind with no digest for an ecosystem (`go`, `snap`, `github` below) gains folding and a snapshot, and still a
  check a run.
- **verified on store.** a fixed object's bytes are hashed as they arrive, and the check is made where the object is
  put in place: after the whole body and before its first asker's last byte (`fizz/cache_hold.fizz`). when its
  digest is known (from its request, or learned from an index), bytes that do not match are not put in place: the
  request is cut short as a fetch that fails is, every request on it too, and the line says `bypass/digest`. a
  fixed object with no digest known is put in place unverified, and its line says `verified: false`.
- **learned digests** are kept in the store beside the objects (`d/`), under the kind's namespace, so a later run
  verifies a fixed object it fetches again without its index. an index's digests are learned only once its body
  decompressed to its end with no error: a truncated stream teaches nothing.
- **conflicts.** a request's own digest (in its path) is the object's. a learned digest that differs from one
  already learned for a name, or from the stored object's verified hash, is a conflict: the name is marked so, its
  object is not served `kept` again, and the next request fetches it plain. a conflict is said in `cache.log`
  (`reason: digest-conflict`) and never resolved by the newer one winning.
- **an unverified object meets its digest.** a fixed object stored unverified, served when a digest for it is known,
  is hashed first: a match marks it verified, a mismatch removes it and the request is a miss. within a run this
  can serve one pair an object a later index then refuses: the run's snapshot holds what was served, and the line
  of the refusal says so.
- **digests** are written `algo:hex` (`sha256`, `sha512`, `sha1`, `blake2b_256`, `sha3_384`; lower-case hex) or as
  npm's `algo-base64` (standard base64, padded). anything else, from a request or an index, is a script error. a
  digest is over the bytes as the origin sent them, before any decoding.
- **an index is trusted as its origin.** pats does not check an index against its `Release` signature: apt does,
  and a learned digest only ever refuses bytes. an origin that lies in its index can make its own files fail to
  store, not make other bytes pass.
- **`--cache-refresh`** makes a run treat no object as fixed: everything of an earlier run is checked.
- **the run says so.** the closing line of a run counts the objects it served `kept` and the age of the oldest:
  `cache dir ~/.cache/pats-store holds 1.2G, 340 objects served unchecked (oldest 6d)`.

### naming a kind in a config

a `cache:` list (on a sandbox or a task) takes kind names beside host entries:

```yaml
cache:
  - deb                    # a kind, with its hosts
  - pypi
  - kind: deb              # a kind on other hosts: these replace its own
    hosts: [mirror.internal.example]
  - files.example.com      # a host entry, as today: no kind, objects under their urls
```

- **a kind's name** is lower-case letters, digits and single hyphens, a letter first, as a harness's is.
- **a line is a kind** when it has no `.`, `/` or `:`: it must name one, or the config is a load error. a host with
  no dot (`localhost`) is written as a mapping, `match: localhost`.
- **`kind:` with `hosts:`** replaces the kind's `hosts` for that list, and keeps its scripts: a different set of
  hosts is a different kind's namespace (above). a machine file's or a `kind: cache` item's keys replace the
  builtin's key by key, as a harness's do.
- **the order** is the list's, a task's entries before its sandbox's, a kind standing where it is written: a request
  is the first entry's that covers it, kind or host entry. a kind named twice in one list is a load error; one in a
  task's list and its sandbox's is the task's. `pats cache kinds --sandbox <s>` prints the resolved list.
- **a `kind: cache` vector** in `pats.yaml` adds kinds or changes a machine's, as `kind: harness` does
  (`harness-registry.md`): `defaults` and `items`, each item with the keys of a `caches` entry.

### the builtins

| kind | hosts | fixed | digest | index |
|---|---|---|---|---|
| `deb` | `archive`, `.archive`, `ports`, `security`.ubuntu.com, `deb.debian.org`, `security.debian.org`, each `/**` | `pool/`, `by-hash/` | by-hash from its path; a deb from the `Packages` that listed it, stanza by stanza (a blank line ends one, `Filename` and `SHA256` both in it) | `Packages`, and `by-hash` under `binary-*/` |
| `pypi` | `pypi.org/simple/**`, `files.pythonhosted.org/packages/**` | the files | `blake2b_256` from the file's path: `/packages/<2>/<2>/<60>/<file>`, 64 hex in all | - |
| `npm` | `registry.npmjs.org/**` | tarballs (`/-/`), named by their path | `dist.integrity` (`sha512-` or `sha1-`), else `dist.shasum`, under the path of `dist.tarball` | packuments |
| `crates` | `index.crates.io/**`, `static.crates.io/crates/**` | `.crate` files, named `crate <name> <version>` from `/crates/<name>/<name>-<version>.crate` | `sha256` from the index line's `cksum`, under the same name | index files |
| `go` | `proxy.golang.org/**`, `sum.golang.org/lookup/**`, `sum.golang.org/tile/**` | `.mod`, `.zip`, lookups, full tiles (not `.p/`) | - | - |
| `github` | `release-assets.githubusercontent.com/**`, `raw.githubusercontent.com/**` | release assets by path, raw files at a 40-hex commit | - | - |
| `snap` | `.cdn.snapcraftcontent.com/**` | `.snap` files by path (name and revision) | - | - |

- the `pypi` and `npm` indexes vary on `Accept`: their object names carry the request's `Accept`, and their
  `response` keeps them past the `Vary`.
- `snap`'s store api is a `POST`, and `github`'s release url a redirect: neither is kept, as before.
- go's module zips are verified by the go command against `sum.golang.org`, and so are not by the cache. `.info`
  is not fixed: the go reference says a version's metadata may change. `@v/list` and `@latest` are not either.
- a tarball or a file fetched before its index is stored unverified, and verified when the index comes (above).

### the record

- **`cache.log`** lines gain `kind` (the kind that named the object, absent for a host entry), and for a fixed
  object `verified` (`true` when its digest was known and matched).
- **results** gain `kept` (an earlier run's fixed object, served with no request). **reasons** gain
  `kind-error`, `digest`.
- **`pats cache kinds`** prints the table as this machine and project see it, with where each key was set.
- **`pats cache check <url>`** says which kind takes a url, the object it names, and whether it is fixed.

## what this gives up

- **an index can refuse its own files.** a hostile or broken origin of a kind can teach a digest that makes a later
  fetch of a name fail to store. it cannot make other bytes pass. digests are per kind, so it cannot reach another's.
- **a wrong `fixed` is served silently.** a kind that calls a mutable url fixed serves an old copy with no request
  to notice. the digest catches it where one is known. `--cache-refresh` and the closing line are the rest. a kind is
  as trusted as a harness: the defaults are pats's, a machine's are its owner's.
- **tls termination is back** for the kinds that need it, with its CA and its delivery (`cache-proxy.md`, step 2).
- **the digest table grows** with every index stored: a `Packages` file of the archive is about 60k lines. it is a
  file per name in the store, and goes with the directory.

## tests

- the table: the builtins load; a machine file adds a kind and changes a builtin's `hosts`; a `kind: cache` item;
  a kind with a script that does not compile is a load error naming it.
- `request`: each call; no call; a failure; two urls on two hosts of one kind sharing an object; `skip`.
- `response`: `store`, `strip`; a `Set-Cookie` never stored; a `Vary` refused unless kept.
- `index`: a `Packages` file, gzip and xz, learning a deb's digest; a line that fails; a truncated stream learning
  nothing; the step budget.
- fixed: served `kept` across runs with no request, once verified; an unverified fixed object checked, not kept; a
  digest mismatch cut short and not stored; a learned digest used in a later run; a conflict refusing `kept`;
  `--cache-refresh` checking a fixed object.
- names: two kinds, one name, two objects; a kind's hosts changed, its old objects not served; two reaches.
- config: a kind line, an unknown one, `localhost` as a mapping, `kind:` with `hosts:`, a duplicate.
- each builtin against recorded urls of its ecosystem: the names, fixed and digests it gives.
- real runs: the tools suite of `cache-real-runs.md` and mason's slicer suite, a warm run's requests to an origin
  counted.
