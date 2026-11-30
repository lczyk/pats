# a cache proxy for a run

status: step 1 of "in steps" implemented, with the departures "as built" lists at the end. builds on
`chained-egress.md` (the cache is an upstream pats starts itself) and shares its entry grammar with
`docs/egress.md`, `egress-except.md` and `egress-when.md`.

## problem

every pair of a run fetches for itself. twenty pairs that each `apt-get install` the same packages download the same
debs twenty times, and the next run downloads them again. the case that asked for it is a project whose rock tasks
pack with rockcraft in an lxd sandbox: each pair pulls the same archive indexes, debs, snaps and release tarballs, and
at `-j 20` most of a pair's wall time is the network.

nothing in pats shares a response between sandboxes:

- **the egress proxy is one per sandbox start**: a sidecar under docker and podman (`startEgressProxy`,
  `src/sandbox/egress.go`), an instance under lxd, a child process under bwrap and the host driver (each session's
  `startProxy`). it filters and audits, and stores no response.
- **an open sandbox has no proxy at all**, unless the machine has one (`chained-egress.md`).
- **what pats does cache is its own, at init**: the harness clis (`harness/` in the cache dir), a bwrap image's
  layers, lxd images from `--image-cache` (`image-cache.md`), the proxy image. each is keyed by a pin or a hash and
  made or fetched by pats, not by an agent. none of them is on the path of a sandbox's traffic, and none folds into
  this.

## proposal

a caching forward proxy that lives for one run and is shared by every sandbox of the run that asks for it: the cache.
a sandbox names what may be cached, pats starts one cache per place, and each sandbox reaches the network through it.
a response one pair fetched is served to the next pair that asks for the same thing, in this run, and in later ones
when the run is given a directory to keep it in.

```yaml
sandbox:
  kind: sandbox
  items:
    rock-lxd:
      driver: lxd
      egress: ~                                       # open: a cache does not need a policy
      cache:
        - .ubuntu.com                                 # a host: its plain http, and its https stays a tunnel
        - 'github.com/*/*/releases/download/**'       # a url entry: this host's https is terminated
        - match: 'release-assets.githubusercontent.com/**'
          key: out.key(req.host + req.path)           # the signed query is not part of the object
```

```
pats run                              # a sandbox with `cache:` caches within the run
pats run --cache-dir ~/pats-cache     # and keeps what it fetched for the next run
pats run --no-cache                   # no cache: every sandbox as if it had no `cache:` key
```

what may be cached is a fact about the experiment's network and lives in `pats.yaml`. where it is kept is a fact about
the machine or the ci and is a flag, as `--image-cache` is and for its reason (`image-cache.md`).

### how it fits pats

the cache is, to the rest of pats, a machine proxy that pats starts itself. `chained-egress.md` already says what a
sandbox does behind an upstream, and each of its rules is the one the cache needs:

| `chained-egress.md` | with a cache |
|---|---|
| a policy sandbox's proxy decides first, then dials through the upstream | a pair's own policy and audit come before the cache, so a hit never passes a `deny` |
| an open sandbox is handed the upstream's proxy env | an open sandbox reaches the cache with no proxy of its own |
| an inspecting upstream's certificates reach every sandbox behind it | the cache's CA reaches every sandbox behind it |
| the upstream must answer before the first pair | a cache that does not start fails the run |
| the upstream's own address is exempt from the dial guard and cut out of lxd's open acl | the same, for the cache's address |

so the egress proxy does not change, and neither proxy knows the other: the egress proxy sees an upstream, the cache
sees clients. what carries this in the code is that an upstream is already a value and not the environment
(`proxy.NewChain`, `MachineProxy` in `Options.Machine`, `src/sandbox/machineproxy.go`). the one change on that side is
that the upstream becomes a sandbox start's (its credential differs per start, below) where today it is the driver's.

the two proxies are built apart and have the same shape, since they do similar things: a policy file that is the
config block verbatim, a standalone `run` command configured by flags with env fallbacks, a `listening` line, a json
audit, a `check` command that decides with the code the proxy runs. where they need the same code they share it as
components that neither owns: the entry decoder and the readings a path is matched by, tls termination and the leaf
signer, the dial guard, the chain to an upstream, the audit writer. how the packages are cut is the implementation's.

### the entries

`cache` is a list on a sandbox, beside `egress` and independent of it. its entries are in the grammar an egress
`allow` list has:

- **a line**: a host (`archive.ubuntu.com`), a suffix when it starts with a dot (`.ubuntu.com`), with an optional port
  (without one, 80 and 443), and an optional url part, a glob or a `~regexp` over the path, and over the query where
  the entry spells its `?`, as an `allow` reads one.
- **a mapping**: `match`, the entry as a line writes it, with any of `except`, `when` and `key`. a mapping that holds
  a `match` and nothing else is a load error that says to write the line.
- **every entry names its host.** a mapping with no `match` is a load error: `egress-when.md` lets a `when` stand
  alone and be asked about every request, and a cache has no use for an entry that terminates every host.
- **`except`** withholds what its items name, as an allow's does (`egress-except.md`).
- **`when`** narrows `match` by whatever else the request holds, a header or a decoded query: starlark over the
  request that gives true or false, with the meaning and the rules `egress-when.md` gives it for an `allow`. `match`
  and `when` together say which requests an entry covers, and nothing about how.
- **`key`** says how: it names the object a covered request is (below).
- **an entry's starlark is a script**, a `when` and a `key` alike, in the one style pats takes starlark in
  (`egress-when.md`, `harness-parse.md`): a body run top to bottom, one line or many, handed `req`, `re` and `out`,
  that returns nothing and says what it means by calling `out`. a `when` calls `out.match(<bool>)` once, a `key`
  calls `out.key(<name>)` at most once.
- **no helper file.** an entry's starlark sees `req` and `re` and nothing else. `egress-when.md` has a `predicates`
  file of shared functions, and the cache has none (later).
- **a method prefix** is a load error: the cache stores answers to `GET` alone.

an entry is read the closed way, which for a cache is "not cached": it covers a request only when every reading of the
path matches it, as an `allow` admits one. a path that is no text (bytes that are no utf-8, a control character) is
never cached, by a bare host entry either.

the entries are asked in order, and each gives one of four answers:

| the entry | what happens |
|---|---|
| its `match` does not match, an `except` withholds, or its `when` gives false | not this one: the next entry is asked |
| its `key` calls no `out.key` | not this one: the next entry is asked |
| it covers the request, with no `key` or a `key` that names the object | this one: the request is the cache's, under that key, and no later entry is asked |
| its `when` or its `key` fails (an error, an `out` call twice or with the wrong kind of value) | the walk ends: the request goes to its origin, a `bypass` |

- **a request no entry takes** is not the cache's. on a host the cache terminates it is passed to its origin over the
  connection the cache holds, unchanged and unstored. it is counted for its pair and has no line in `cache.log`.
- **a failure ends the walk** and is not a "not this one": what an entry meant by a script that failed is not known,
  so nothing later is let cover the request either. the line says `reason: when-error` or `key-error`.
- **what an entry's starlark sees** is `req` as `egress-when.md` gives it ("what a predicate sees"): the host as a
  policy compares it, headers and decoded query as tuples under lower-case names, and one reading of the path.
  - a `when` is asked as an `allow`'s is, about every reading of the path, and holds only when it holds of each.
  - a `key` is asked once, about the path as sent. the entry has by then matched every reading, and two spellings
    of one path are two objects, as under the default key.
- **a task may set `cache`**, a list too. its entries go before its sandbox's, for that task's pairs. a task with
  `cache` paired with a sandbox that has none is a load error, as for `egress`.
- **a harness's hosts are never the cache's.** an entry whose host covers a host the harness of an agent using the
  sandbox needs (its `egress.allow`), or an endpoint a key is bound to (`key-proxy.md`), is a load error naming both.
  inference is neither terminated nor stored.

### what is terminated

the rule is the egress proxy's, so there is one to learn:

- **a bare host entry** covers what the cache sees in clear on that host. that is its plain http. the host's https
  stays a tunnel the cache never decrypts.
- **a url entry**, one with a url part, is the opt-in to tls termination for its host: the cache presents a leaf from
  its CA on the entry's ports and sees each request. a bare host entry on a host another entry terminates then
  covers its https too.
- **an `except` and a `when` need a url entry**, as they do in an egress list: both are asked about a request, and a
  bare host shows none over https. a mapping whose `match` is a bare host with either beside it is a load error that
  says to write `host/**`.
- **a `key` does not.** `match: .ubuntu.com` with a `key` names the objects of that host's plain http and leaves its
  https a tunnel, which is how one mirror's debs become another's without terminating anything.
- **everything else is piped untouched.** a host no entry names, a port no entry names, and whatever is not tls on a
  terminated port: the cache checks the dial (below) and copies bytes. it is not a policy, and it binds no tunnel to a
  name and refuses no protocol. a sandbox that wants that has an `egress` policy.

termination has the ceilings `docs/egress.md` lists for it: http/1.1 to the client, no websocket upgrade, and a client
that does not trust the bundle fails its handshake, closed. so:

- **a tool that pins certificates** fails on a terminated host. keep its hosts out of url entries.
- **what runs in an instance the sandbox itself starts** (rockcraft's build instances, a nested container) is handed
  whatever proxy env its launcher passes on and none of pats's trust. its plain http is cached and its https to a
  terminated host fails. a host such a tool fetches over https stays a bare host entry.

### the key

two requests are one object when their keys are equal.

- **by default the key is the request's url**: scheme, host, port, the path as sent, the query as sent. two spellings
  of one path are two objects.
- **one reading of where a request goes.** the scheme is the connection's (`https` on a terminated one), the host is
  as a policy compares it (lower-case, idna ascii, no trailing dot) and the port is always written, the default one
  too. on a terminated connection every request's `Host` must name the host it was opened for, as the egress proxy
  requires, and a plain request whose `Host` and target disagree is refused. the entries, the key, the dial and a
  check across runs all go by that one reading.
- **`key`** on a mapping entry is a script that names the object instead. it is asked about a request `match` and
  `when` already cover. it sees the request and never the answer: the cache looks an object up before there is one.
- **`out.key(<name>)`** names it: a string of 1 to 1024 bytes. a script that never calls it says "not this one":
  the entry does not cover the request after all, which goes on to the entries after it, as one an `except`
  withholds does. so a `key` that has to take a url apart to name it need not have a `when` take it apart first.

  ```yaml
  - match: 'release-assets.githubusercontent.com/**'
    key: out.key(req.host + req.path)    # one line: a signed query is dropped

  - match: '.ubuntu.com/**'
    when: out.match("/pool/" in req.path and req.path.endswith(".deb"))
    key: |
      # one deb, whichever mirror served it. ports is another archive, with its own name.
      family = "ports" if req.host == "ports.ubuntu.com" else "main"
      out.key("ubuntu-deb/" + family + req.path[req.path.index("/pool/"):])

  - match: 'files.pythonhosted.org/packages/**'
    key: |
      # /packages/ab/cd/<60 hex>/requests-2.32.3-py3-none-any.whl: the path holds the file's hash
      parts = req.path.split("/")
      if len(parts) == 6 and len(parts[4]) == 60:
          out.key("pypi/" + "".join(parts[2:5]) + "/" + parts[5])
  ```

- **an error ends the walk** (the entries, above): a script that fails, an `out.key` called twice or with no such
  string. the request goes to its origin, the line in `cache.log` says `bypass` with `reason: key-error`, and the
  pair's record counts it. a script that names nothing has answered, and is not counted.
- **more can be said later** by more on `out` (`out.ttl(...)`, say): a script says more by calling more, and none
  written before changes.
- **objects named by a `key` are apart from those named by a url**, and apart by `key`: the stored name holds a hash
  of the `key`'s source. two entries share an object only when both are written the same, so a `key` cannot shadow
  another entry's object by accident. an edited `key` names new objects, and what the old one stored is not found
  again.
- **a wrong `key` serves the wrong bytes**, to every pair. that is the config author's, as a wrong `allow` is, and
  only the author's: an agent picks urls and never a key. a request reaches the cache only once its own pair's policy
  has let it through, so under the default key a hit is always a url the asker was allowed. a `key` is what can cross
  that: one that folds a url one sandbox denies into a url another allows serves the second what the first could not
  fetch, since the key says they are one object. `pats cache check` prints the key, and a `key` that drops part of a
  url is written for hosts where that part does not pick the content.
- **an origin that varies its answer without saying so** (on `Accept`, on `User-Agent`, with no `Vary`) is not for the
  default key: the first asker's answer is everyone's. a `key` names the header in, as
  `out.key(req.host + req.path + " " + req.headers.get("accept", ("",))[0])` does, or the host stays out of `cache`.
- **a response that varies on `Accept-Encoding`** is stored under the request's value of it beside the key. one that
  varies on anything else is not stored (below).

`when` and `key` need starlark in the proxy, which `egress-when.md` needs too: whichever of the two is built first
brings it. until then a mapping takes `match` and `except`.

### what is stored

a request that carries an `Authorization` or a `Cookie`, or a url with a user in it, is not the cache's at all: it
goes to its origin, is not looked up, joins no fetch, and its answer is not stored (`bypass`, `reason: credentials`).
so an answer fetched without a credential is never what a request with one is given, nor the other way round. those
are the credentials the cache knows. a host that takes one another way (an `X-Api-Key`, a token in the query) answers
per caller without the cache seeing why, and stays out of `cache` unless a `key` names that part in.

an answer is stored when all of these hold, and never otherwise. each names the `reason` its `bypass` has in
`cache.log`:

- the request is a `GET` with no body, covered by an entry, with no credential (above). a `GET` that has a body goes
  to its origin as a request with a credential does (`body`).
- the answer is a `200` (`status`) whose body arrived whole, by its `Content-Length` or its final chunk
  (`incomplete`).
- the answer has no `Set-Cookie` (`set-cookie`), no `Cache-Control: no-store` (`no-store`), and no `Vary` beyond
  `Accept-Encoding` (`vary`).

`Cache-Control: private`, `no-cache` and `max-age`, `Expires` and `Pragma` are not read: freshness is the rule below,
not the origin's.

a stored object answers:

- **a `GET` for its key**, with its status and headers as stored and nothing added: no `Age`, no `Via`, no marker. an
  agent is not told it was served from a cache. the record is `cache.log`. what is stored of a head is what the origin
  said of the object: the headers of one connection (`Connection` and what it names, `Transfer-Encoding`,
  `Keep-Alive`, `Trailer`, the proxy ones) are not kept, trailers are not kept, and each answer is framed anew, with a
  `Content-Length`.
- **a `HEAD`**, from the stored `GET`. with nothing stored it goes to the origin (`head`), and a `HEAD` never makes
  or replaces an object, whatever the origin answers.
- **a `Range` request** for one range of bytes (`bytes=a-b`, `a-`, `-n`), as a `206` cut from the stored whole with
  the `Content-Range` and `Content-Length` of the cut and the object's other headers, or a `416` past its end. the
  bytes are the stored ones, so of the encoded form where the origin sent one. several ranges, another unit and an
  `If-Range` go to the origin and are not stored. with nothing stored every `Range` request goes to the origin, and
  its answer is not stored (`range`, for each).
- **a conditional request**, by the stored validators as rfc 9110 compares them: `If-None-Match` by the weak
  comparison, and `If-Modified-Since` only without one. the answer is a `304` with the stored validators, or the
  object. with nothing stored it goes on as sent, and only a whole `200` is stored (a `miss`, where a `304` from the
  origin is a `bypass` by its `status`).
- **any other precondition** (`If-Match`, `If-Unmodified-Since`) goes to the origin, and its answer is not stored
  (`precondition`).

each of these, answered from an object, is a `hit`, and its `status` in the log (`200`, `206`, `304`, `416`) says
which.

the stored representation is the one the origin sent, encoded as it was: nothing is decoded or recompressed. so the
cache asks its origin with the client's `Accept-Encoding` as sent and has go's transport decode nothing, where the
egress proxy leaves that to the transport when a client sends none.

a redirect is passed back and never followed: the hop it names is the client's to make, through its own policy. errors
(`4xx`, `5xx`) are passed back and not stored.

- **one fetch for a key.** a fetch writes to a file of its own beside the store, which becomes the object only once
  the body is whole (below). a plain `GET` for a key being fetched, with the same `Accept-Encoding` as the request
  that began it, waits on that fetch.
- **nobody is sent an answer that may not be stored.** the wait lasts until the origin's head is in. if the answer may
  be stored (the rules above), every waiting request is sent the head and then the body from the file as it grows, the
  first asker the same way, so a slow client holds nobody up. if it may not (a `Set-Cookie`, a `no-store`, a `Vary`, a
  status that is no `200`), it is the first asker's alone, and each of the others makes its own request to the origin,
  as if there were no cache.
- **`HEAD`, `Range` and conditional requests never share a fetch**: each waits for it to end and is then answered from
  the object as above, or goes to the origin when the fetch stored nothing.
- **a fetch nobody waits on any more** is abandoned and nothing is stored. one that fails after its head cuts every
  request on it short, as its own fetch would have been, and nothing is stored.
- **a full disk** stops the storing, not the serving, and is said once. the fetch whose write failed is a failed
  fetch: every request on it is cut short, and nothing of it is kept. what the cache already holds is served on to the
  end of the run, so nothing a pair was served changes. what it could not store goes to its origin for each request
  from then on, and is then outside the snapshot: the record says `bypass`, `reason: disk-full`.

### freshness

a run is the unit pats compares, so within one a stored object does not change. a run here is one invocation: the
repeats of `pats run -N` go through one queue (`repeats.md`) and one cache, and share its snapshot. a `pats judge` or
a `pats score` is an invocation of its own, with a cache of its own, which the runs a `pats score -N` scores share.

an invocation that uses two places (a docker sandbox and an lxd one) has two caches:

- **without `--cache-dir` the snapshot is a cache's.** each has a store of its own and freezes for itself, so two
  pairs on two places may be served different bytes for one url.
- **with it the snapshot is the invocation's.** the caches share the directory, and each object in it carries the
  mark of the invocation that last fetched or checked it. a cache that finds this invocation's mark serves the
  object as it is: the other cache's fetch or check stands for its own. so every pair of the invocation sees one
  snapshot, whichever place it ran on.

- **within a run** an object fetched or checked in this run is served as it is until the run ends, whatever its
  headers say.
- **across runs** (`--cache-dir`) an object from an earlier run is checked the first time this run asks for it, and
  not again once a check has had its answer: a conditional request with the object's validators.
- **a check goes where the object came from.** an object keeps the url it was fetched from, and its validators are
  that origin's word and nobody else's. so the conditional request is made only when the asking request names that
  same url. under a `key` that folds several urls into one object, a request for another of them is not a check: it
  is fetched plain from the url it names, which has just passed its own pair's policy, and what comes back replaces
  the object. no request is ever made to a url other than the one a pair asked for, and no origin is asked to vouch
  for another's bytes. an object stored without a validator is fetched again in the same way.
  - a `304` serves the stored object, head and body as stored: its own headers are not merged in. one that carries
    what would keep a `200` out of the store (a `Set-Cookie`, a `no-store`, a new `Vary`) removes the object, and the
    request is made again without the condition and treated as any miss.
  - a `200` replaces the object, by the rules for storing one.
  - any other answer is passed back as it is. a `404` or a `410` removes the object, and any other leaves it,
    unchecked, for the next request to check again.
- **a check is shared and lazy.** requests that arrive during the check wait on it, as they do on a fetch. nothing is
  checked at start, and what a run never asks for is never checked.
- **an origin that cannot be reached for the check** fails the request, as it would with no cache. a stale object is
  not served.
- **every object is checked.** nothing in a config marks one as never changing: a run costs one conditional request
  for each object of an earlier run it uses, and in return no run serves from an old directory without the origin
  having agreed to it (later).

### the store

- **the store is behind one seam.** the cache asks six things of it and nothing else: read an object by its name,
  head and body; hold a name against the other caches of the invocation, while it is fetched or checked; put a
  whole object in place, unless one with this invocation's mark is there already; set an object's mark, after a
  check; remove one; say how much it holds. a fetch in progress is never the store's: it is
  the cache's own file, and the store only ever sees objects that are whole. a directory is the one store this
  proposal has, and what else could stand behind the seam is `cache-backends.md`.
- **within a run** the store is a directory of the run's own, under pats's temp root, removed with the run.
- **`--cache-dir <dir>`** names a directory that outlives it, with `PATS_CACHE_DIR` as its fallback and `--no-cache`
  over both. pats makes it when it is missing. every command that starts a sandbox takes the two flags (`run`,
  `judge`, `score`). with `--no-cache`, or where no sandbox the invocation selected has a `cache` key, the directory
  is not opened and not locked.
- **one file an object**, its stored head and its body, written beside its place and renamed into it, so a reader sees
  an object whole or not at all. a file that does not read back as an object (cut short, a bad head) is a miss and is
  replaced. pats makes the directory for the user alone (`0700`). an object is opened without following a link, and
  what is there and is no regular file is a miss that is left where it is.
- **one invocation a directory, at a time.** pats takes one lock on the directory, before anything of a cache is set
  up, and holds it until the last cache has stopped: an exclusive `flock` on a `lock` file in it, not waited for, as
  `.pats/lock` is taken on a project (`lockConfigDir`, `internal/eval/lock.go`). it is one lock for the whole
  invocation: every repeat of a `run -N`, every run a `score -N` or a `judge` goes through. the command takes it
  once, before its first run, and not run by run as `score` takes `.pats/lock` today. the kernel drops it when pats
  exits, so a
  killed run leaves none. this is what makes one snapshot a run true of a directory: nothing outside the invocation
  replaces an object under it.
- **a lock not taken is a start error**, each with its own words, and nothing falls back to running without the
  directory. held by another: `another pats command is using ~/pats-cache (lock held)`. a directory that cannot be
  made or written, a `lock` that is a link or no regular file (it is opened without following one, and looked at
  once open), and a filesystem that refuses the `flock` (some network ones) each say which.
- **the lock is the invocation's, not a cache's.** the caches of one invocation (two places) share the directory
  under it.
- **one fetch for a key, across those caches too.** inside one cache a second request waits on the first one's
  fetch (above). two caches cannot see each other's fetches, only the directory, so the same wait is made through
  it: a hold on the key, a `flock` on a file under `tmp/` named by a hash of the key and its `Accept-Encoding`
  variant, so a key of any length or spelling is one file name, and two variants are two holds.
  1. a cache asked for an object looks in the directory. one with this invocation's mark is served, with no hold.
  2. otherwise (nothing there, or an earlier run's object that wants its check) the cache takes the key's hold,
     waiting for it if another cache has it.
  3. holding it, the cache looks again. if the other cache put the object in place meanwhile, it is served, and
     nothing is fetched.
  4. if not, this cache fetches or checks. its own waiting requests are sent bytes as they arrive, all but the
     last: the object is put in place with the mark before any request is sent the whole of it. then the last
     bytes go out and the hold is let go. a mark set by a `304` is written as a put is, a whole object renamed
     into place.
  5. an answer that may not be stored lets the hold go as soon as its head says so, and a fetch that fails lets it
     go with nothing put in place. the next cache to take the hold then finds nothing and fetches for itself.
- **why the last bytes wait for the put.** were a request sent the whole object before it was in place, a put that
  then failed, or a cache that then died, would leave the directory empty, the other cache would fetch for itself,
  and an origin that had changed meanwhile would give it other bytes. two requests of one invocation would then
  have had different bytes for one key. the model (`fizz/cache_hold.fizz`) found it, and checks the order that
  closes it.
- **what that gives.** no stored object is fetched twice in an invocation, and no two requests of it that were
  answered from a shared fetch or the directory are sent different bytes for one key. what it does not cover is an
  answer that may not be stored: each cache, and each request after the hold is let go, asks the origin for itself,
  as with no cache. a cache that dies holding a key lets it go, since the kernel drops a dead process's locks, and
  loses nothing but its own fetch. the requests that waited in the second cache are answered from the directory
  once the object is whole.
- **a hold does not outlast its fetch.** a fetch whose origin sends no head within a minute, or no byte for a
  minute, is given up as a failed fetch: its requests are cut short and the hold is let go. so a cache waits on
  another's hold no longer than that other waits on its origin. a check that fails is one answer for the requests
  waiting in that cache, and the other cache, taking the hold after, asks once for its own.
- **the hold is only ever one, and never held while waiting for another**, so two caches cannot wait on each other.
- **it needs one lock through both mounts**: a docker bind and an lxd disk device of one directory, on one machine,
  which is the only way two places share a directory at all. pats checks it when the caches start: the first takes
  a probe hold, the second must be refused it, and a directory where it is not is a start error naming both
  places. a mount that copies (lxd's pushed files) is never used for the store.
- **the directory is the user's.** pats adds objects to it and replaces them, and takes away only an object its
  origin has withdrawn (a `404` or a `410` to a check) and what a killed cache left (next). there is no eviction,
  `pats clean` does not look at it, and it is emptied by removing it. the closing line says its size.
- **what a killed cache left.** fetches in progress and the holds' files are under `tmp/` in the directory, on its
  filesystem so the rename is one. `tmp/` is pats's own and nothing of the user's belongs there. a killed pats
  lets its lock go, but its caches may outlive it, so the lock alone does not say nobody writes there: every cache
  on the directory keeps a shared `flock` on `<dir>/serving` for its life. the invocation's first cache takes it
  alone first, is refused while a cache of an earlier invocation still holds it, and then removes what is in
  `tmp/`, regular files only, without following a link. as built (step 3).
- **how the cache reaches it** is the driver's: bound into the cache's container under docker and podman, as the
  project and a pair's temp dirs are bound today; a disk device on a local lxd server, which is new to pats, whose
  lxd sessions copy a mount in and sync it back and so could not hold a store two processes write; the path itself
  under bwrap and the host driver. a daemon that does not see this machine's paths cannot bind them, which holds for
  every bind pats makes.
- **what the cache writes is the user's**, to tar and to remove, under every driver. a container's cache is started as
  the user's own uid and gid, as the agent's container is, and not as the user the proxy image names (the sidecar's
  `65532`). the run's own store, a temp dir of the user's, needs the same.
- **under lxd the device's ids are shifted** (`shift=true`): a file then has the same owner's number inside the
  instance as on the machine. so the cache runs there under the number of the user's uid and gid, and not as the proxy
  image's `patsproxy`, and what it writes comes out as the user's. pats checks it when the cache starts: the cache
  writes a file, and pats reads its owner on the machine. a server that cannot shift, or a file that comes out as
  another's, fails the start, naming the flag and the sandbox. without the flag that sandbox caches within the run.
- **a remote lxd server** cannot reach a directory of this machine. `--cache-dir` with a sandbox on one is a start
  error naming the sandbox, and without it that sandbox caches within the run.

### who uses it, and the guard

- **every sandbox with a `cache` key**: a pair's, a judge's, a step sandbox's, a preflight's.
- **not `pats init`.** a `build:` and a `provision:` fetch outside the cache, as they are outside chained egress
  today. caching what an image is built from is a spec of its own (later).
- **a policy sandbox** changes nothing the agent sees: its proxy is given the cache as its upstream.
- **an open sandbox** gets the cache as `HTTP_PROXY` and `HTTPS_PROXY`, both cases, the way an open sandbox behind a
  machine proxy gets that proxy. its `NO_PROXY` is pats's own here and not the machine's: `localhost`, `127.0.0.1` and
  `::1`, since a server the agent starts in its own sandbox is not the cache's to dial. its direct route stays: a tool
  that ignores the proxy env works as before and is not cached. that is silent, and the pair's record is where it
  shows (few requests seen).
- **sudo.** `sudo` resets the environment by default, so `sudo apt-get install`, the commonest fetch an agent makes,
  would miss the cache, and on a policy sandbox has no route at all today. the rule pats writes for the agent
  (`/etc/sudoers.d/pats`, lxd with `sudo: true`) is one line, `NOPASSWD:ALL`. this adds a second, where the sandbox is
  given proxy env: a `Defaults` for that user whose `env_keep` names the proxy variables in both cases and the trust
  variables pats sets (`docs/egress.md` lists them). nothing else of sudo's changes. that rule is the only sudo pats
  sets up. under another driver a sudo is the image's own, and what it runs is not cached unless the image keeps the
  variables itself.

the cache dials from where it runs, which is not where the sandbox is, so it must never reach more than the sandbox
could. each scope (below) carries what its sandbox may reach, and the cache refuses the rest:

| the sandbox | private, link-local and cgnat targets |
|---|---|
| open, docker, podman, bwrap or host | dialled: the sandbox reaches them itself |
| open, lxd | refused: the ranges its bridge acl rejects (`openRejects`) |
| with an `egress` policy | refused unless the policy has `allow-private` |

the last row closes a gap the cache would otherwise open: behind an upstream a pair's proxy checks literal addresses
only, and the name is resolved by the upstream (`chained-egress.md`). here the upstream is pats's, so it checks the
address it dials. for every scope the cache refuses the unspecified address, pats's egress pool and its own listener.

- **loopback is whose it is.** in a container or an instance the cache's loopback is the cache's own and no sandbox's,
  and is refused for every scope. under bwrap and the host driver the cache is on the machine, whose loopback an open
  sandbox there reaches itself: it is dialled for that sandbox, and refused for one with a policy that has no
  `allow-private`, as a private target is.

- **behind a machine proxy the cache is in that same position.** what it dials through the machine's proxy is resolved
  there, so the cache checks literal addresses and the direct dials `NO_PROXY` selects, and no more. that is the limit
  `chained-egress.md` states for every sandbox behind a machine proxy today, moved one hop, and not a new one.

### scopes

the cache serves sandboxes with different entries and different reach, and one log has to say which pair asked.

- **a scope** is one sandbox start: its policy and a label (the pair, the judge sample, the step, the preflight).
- **a policy** is what a start may have cached and may reach: the entries (the task's, then the sandbox's) and the
  guard's row. there is one for each sandbox and task that can meet, all of them known from the
  config, which is checked when it loads. the cache is handed every policy of its place when it starts, with a secret
  drawn for the invocation.
- **the credential.** each start's upstream url carries a token, `http://<token>@<cache>:<port>`, the basic auth an
  upstream already takes. pats makes the token when it starts the sandbox: the policy's name and the label, signed
  with the secret. the cache checks the signature and reads the scope from the token, so nothing is registered while
  it runs, and a start that is retried just makes another token. a request with no token or a bad one is answered
  `407`, so another client of a shared daemon cannot use the cache.
- **who sees a token.** a policy sandbox's agent never does, since only its proxy holds it. an open sandbox's agent
  sees its own, which opens nothing it does not have. every message naming the url redacts it, as for a machine
  proxy's password.

### topology

one cache per place a run uses: per container daemon, per lxd server, and one on the machine for bwrap and the host
driver. it starts before the first sandbox of that place does, a preflight's and a step sandbox's included, and only
when a sandbox the invocation selected there has a `cache` key. it stops when the invocation ends, after its totals
are read: `run` and `judge` have a place for that today (`sandbox.Shutdown`, deferred), and `score`, which only opens
and closes step sandboxes, gains one. the order at the end is: every sandbox behind the cache is closed, the totals
are read, the cache is stopped, and a fetch still going then is abandoned, as one nobody waits on is. it is the first
thing in pats that lives for a whole run.

- **docker and podman**: a container on the engine's default network, where the egress sidecars have their way out and
  open sandboxes sit. the image is the egress proxy's, which is the pats binary, started as `pats cache run`. it is
  labelled and leased as every container of a run is (`runLabels`, `holdLease`), so a dead run's is taken by `pats
  clean` and the sweep at a run's start.
- **lxd**: an instance from the proxy image on the shared uplink (`patsup`), where each pair's proxy has its second
  nic. an open sandbox's bridge acl cuts the cache's address out of what it rejects, as it does a machine upstream's.
  the instance carries the run's and the owner's stamps every instance of a run does (`user.pats.run`,
  `user.pats.owner`), so the run's lease on the server judges it and `pats clean` takes it with the rest of a dead
  run.
- **bwrap and the host driver**: a child of pats, as their egress proxy is, listening on the machine's loopback. a
  bwrap sandbox with a policy reaches it through its own proxy, which runs on the machine, and an open one shares the
  machine's network. it is started as that proxy is (`startProxyChild`), so it dies with pats, and a killed run leaves
  no process: only the run's own store, a temp dir that `pats clean` takes as any other.
- **the binary** is the egress proxy's in every case, by the same pins and the same staleness check (`proxyMismatch`).
  `pats init` pins a proxy today only for a sandbox with an `egress` mapping, and a `cache` key now asks for one too.
- **its config** in a run is not the standalone policy file (commands, below): it is the table of the place's
  policies, the secret and the CA, in a form that is pats's own protocol with its cache and no user setting, as the
  `PATS_EGRESS_*` keys are. it reaches the cache as the egress proxy's config does, secrets by env and never on a
  command line. a cache started in this mode with no table or no secret does not start.
- **its CA** is minted by pats when the cache starts, the key by env only. it is valid for thirty days, where a pair's
  is for a day (`GenCA`): the key dies with the cache, so the length costs nothing, and an invocation that outlasts it
  is not one pats has. a leaf is minted again before it expires. when any policy of the place terminates a host, the
  certificate goes where a machine proxy's `SSL_CERT_FILE` goes today, both halves of it: into the roots a pair's own
  proxy verifies its upstream leg by, since that proxy is the tls client when it terminates the host too, and into the
  bundle every sandbox behind the cache is given, since the agent is the client when its proxy only tunnels. under the
  host driver termination needs the bundle the user vouches for, as the egress proxy's does there.
- **origins are verified** against one bundle a cache: the system roots where it runs (the proxy image's, the proxy
  instance's, the machine's) and the machine proxy's trust. not a sandbox image's roots, as a pair's proxy takes when
  it terminates tls: an object is served to sandboxes of several images, and is as trusted as whatever verified its
  fetch, so there is one answer to what that was. an origin that bundle does not vouch for fails as any handshake
  does, for every pair alike: one only a sandbox image's own CA vouches for is not fetched through the cache (open
  questions).
- **a machine proxy** becomes the cache's upstream, with its `NO_PROXY` and its trust, and the rules of
  `chained-egress.md` then hold one hop further out. an upstream on the machine's loopback stays a start error under
  the container drivers.
- **a cache that dies** fails the pairs behind it as errors that name it, not as agent failures, and no pair starts
  after it. nothing falls back to a direct route: that would change what the run measured without saying.

the run says so before its first pair, as it does for an upstream: `cache on docker: this run only`, or `cache on
docker: ~/pats-cache`. a dry run prints the same plan.

### the record

- **`cache.log`** in the run dir: one json line per request an entry covered. `ts`, `pair` (the scope's label),
  `method`, `url`, `key`, `result`, `status`, `bytes`, `ms`, and where they apply `reason`, `stored` (when the object
  was), `fetch_ms` (below) and `error` (what a failed fetch's origin, or the store at the write that stopped the
  storing, said, cut to 200 bytes). `result` is one of:
  - `hit`: served from the store.
  - `miss`: fetched and stored.
  - `shared`: served from another request's fetch.
  - `checked`: an earlier run's object, a `304`.
  - `replaced`: an earlier run's object, fetched again.
  - `bypass`: covered and not stored, with a `reason`. each is named where its rule is: `credentials`, `body`,
    `status`, `incomplete`, `set-cookie`, `no-store`, `vary`, `head`, `range`, `precondition`, `when-error`,
    `key-error`, `store`, `store-error`, `disk-full`.
  - `failed`: the origin gave no answer to pass on. the `reason` is the egress audit's for the same trouble (`dial`,
    `upstream: <status>` behind a machine proxy, a tls failure), there is no `status`, and `ms` is how long it took
    to fail.
- **`ts`** is when the cache had read the request's head, by the cache's own clock: rfc 3339, utc, to the
  millisecond.
- **what no entry covers** is counted and has no line.
- **one `cache.log` a run, and none a pair.** pats is its only writer: it reads each cache's log as it arrives and
  appends each line to the `cache.log` of the run its scope belongs to, so two caches of one invocation share a file
  and the repeats of `-N` each have their own. a scope always has one run: a pair is a run's, and so is a judge's
  sample and a step of a `score`, which are of the run being judged or scored. so the runs a `score -N` scores
  share a cache and each gets its own lines, appended to its `cache.log`.
- **a pair's `metadata.json`** gains a `cache` record: the entries in force, where the store was, and the counts of
  each result, the bytes served from the store and the bytes fetched. pats asks the cache for a scope's totals when
  its sandbox closes, over the driver's exec channel, not the network: a machine cannot always dial its own
  containers.
- **the run's closing line** has the totals, `cache: 412 hits, 3.1 GiB served, 88 fetched`, with the directory's size
  when there is one. `pats report` prints hits and bytes per pair.
- **`egress.log` does not change.** a policy pair's proxy still records every request it let through, whether the
  cache answered it or the origin did.

timings are what this is for and what it skews: the pair that fetches first is slower than the one served from the
store, and a run on a warm directory is faster than one on a cold one. the record is there so a comparison can account
for it, and `--no-cache` is the run that has none.

so the log has to hold what a later account of "this run, had nothing been cached" needs, though pats does not make
that account yet (later):

- **`ms`** is what the request took as the cache answered it, from `ts` to its last byte out. for a `miss` and a
  `bypass` that is the fetch. for a `shared` it is the wait on another request's fetch, which the pair really spent.
  for a `checked` it holds the check's round trip.
- **`fetch_ms`** is what fetching the whole object from its origin took, from the request out to its last byte in,
  measured when it was fetched and kept with the object, in a directory too. every line answered from an object
  carries it: a `hit`, a `checked`, a `shared`, and a `miss` and a `replaced` for their own fetch. a `checked` keeps
  the body's, not the check's. a `bypass` has none: its `ms` is already what the origin took.
- **what that gives**: for a whole `GET` answered from an object, `fetch_ms` in place of `ms` is about what the
  request would have taken with no cache, and `ts` with `ms` places each request in the pair's time, so requests a
  pair made at once are not counted twice.
- **what it does not give.** the log is of what an entry covered, which is all a cache changes: what a pair fetched
  outside it took what it took, and is in no line. two caches of one invocation each stamp by their own clock,
  which is one clock on one machine and may not be where a place is a vm or another server.
- **it is an estimate, and the log says where it is weak.** an object from a directory was timed by another run,
  perhaps on another network and another day, and `stored` says when. a fetch several requests shared was as fast
  as its origin, not as each client. a `HEAD`, a `Range` or a `304` answered from an object would have cost less
  than the whole (`status` tells them apart), and `fetch_ms` can be less than `ms` for a client slower than the
  origin. a run's true time with no cache is a `--no-cache` run.

### commands

```
pats cache run --policy <file> [--dir <dir>] [--listen <addr>] [--ca-cert <pem> --ca-key <pem>] [--log <file>]
               [--allow-private]
pats cache run                                    # as pats starts it: no flags, all by env
pats cache check <sandbox> [--task <name>] [-H 'name: value'] <url>
pats cache log [--run <run>] [<pair-dir>]
```

- **`run`** is the cache, and runs without a `pats.yaml`, a sandbox or docker. the policy file is a `cache:` list
  verbatim, and an unknown key in an entry is an error. every flag has a `PATS_CACHE_*` fallback, which is how pats
  configures it. it reads its upstream from the proxy env, as `pats egress run` does, prints `listening <addr>` on
  stderr once the port is open, and logs to stdout unless `--log` names a file. with `--policy` it has one scope,
  that file's, asks for no token, and refuses private targets unless `--allow-private` says otherwise. `--dir` is
  its store, a `--cache-dir` when a run gives it one, and without it a temp dir of its own that goes when it stops.
  it takes no lock: that is the invocation's, and by hand it is the user's care. `pats egress ca` makes a CA for
  it. the two compose by hand as they do in a run: `HTTPS_PROXY=http://127.0.0.1:8081 pats egress run ...` filters
  and then caches.
- **with no `--policy`** it is the form pats starts: the place's policies, the secret and the CA by env (topology),
  and it does not start without them.
- **`check`** says whether a url would be cached for a sandbox: the entry that takes it, the key, whether its host is
  terminated or tunnelled, and each entry asked before it with its answer from the table (the entries). `-H` gives a
  header, repeatable, since a `when` and a `key` may read one.
- **`log`** is `cache.log` as a table, for one pair when given its dir.

## the snap

the strict snap (`snap.md`) runs docker and local lxd, and the cache needs nothing it lacks:

- no host process: the cache is a container or an instance there. the child-process form is the bwrap and host
  drivers', which the snap's build leaves out, behind the same tags.
- the binary is the snap's own, static, copied into lxd's proxy image as today, and the published proxy image under
  docker. no new artefact, so the publish job waits on what it waits on now.
- the run's own store is under the cache dir (`~/snap/pats/common/cache/pats/tmp`), which the docker snap's daemon
  sees.
- `--cache-dir` must be where the snap reaches: under the real home and not in a hidden directory at its top, or under
  `~/snap/pats/common`. elsewhere is a start error that says so. what the cache writes there is the user's, which
  `home`'s owner rules need.

## what changes in code

- `internal/config`: `cache` on `Sandbox` and `Task`, its validation, the harness-host check.
- `src/sandbox/proxy`: the shared components cut loose from the egress proxy where they are not already, and
  starlark for an entry (`when`, `key`), which `egress-when.md` shares.
- a cache package beside it: the store, the key, freshness, the scopes, the log.
- `src/sandbox`: the cache as a run-scoped resource of each driver, its place in `pats clean`'s order, the upstream on
  a start's spec, lxd's disk device and its sudo rule.
- `internal/eval`: the directory's lock, starting and stopping the cache around an invocation (`score` too), the
  scope per start, the totals, and init pinning a proxy for a `cache` key.
- `cmd/pats`: `pats cache`, the two flags.
- docs: `docs/egress.md` (a section and the commands), the readme, `pats.example.yaml`.

## in steps

1. plain http: bare host entries, the run's own store, the scopes and the guard, lxd's sudo rule, docker and lxd,
   the record. a url entry is a load error until the next step. this alone covers the archive.
2. termination: url entries and `except`, the cache's CA and its delivery. as built: the CA is minted per place
   when one of its policies has a url entry, valid 30 days, its key passed by env and never written. its cert is
   appended to a machine proxy's trust, after the pair's own CA in the bundle, so neither replaces the other.
3. `--cache-dir`, its lock, and the check across runs. as built: on `pats run` only, since judge and score start no cache
   yet. the probe is the first cache's hold, which each other cache must be refused, so it is made only when two
   places share the directory.
4. `when` and `key`, with `egress-when.md`. as built: `key` came with step 1 and `when` here. every `when` and `key`
   asked about one request spends from one step budget, the egress `when`'s per request.

## later

nothing in this section is in the proposal. a key or a command named here (`store`, `pats cache refresh`) is not in
the grammar above, and a config that writes one is refused.

- **the account itself**: what a pair and a run would have taken with no cache, from `cache.log`, in `metadata.json`
  and `pats report`.
- **`store` on an entry**, the third question after which requests (`match`, `when`) and as what (`key`): may this
  answer be kept. starlark over the request and the answer, asked once the answer's head is in, that keeps what the
  fixed rules refuse or refuses what they keep. it is for an artefact served with a credential or a `Set-Cookie` that
  every pair may still share. under a held key (`key-proxy.md`) the header is a placeholder that differs per pair, so
  such an entry keys it out.

  as built, in part: `store` is in the grammar, handed `req`, `resp`, `re` and `out`, and `out.store(True)` keeps a
  whole `200` past a `Set-Cookie`, a `no-store` or a `Vary` (never past a status, a trailer or a body cut short),
  `out.store(False)` refuses (`store`), no call leaves the fixed rules, a failure keeps nothing (`store-error`). the
  `Set-Cookie` is not stored. a `304` at a check is asked about the same way. it shares the request's step budget.
  not built: a request with a credential still passes by before any fetch, so `store` is never asked about one.
- **objects that are never checked.** a `key` marking, by a call on `out`, what a url names for good (a pool deb,
  a blob addressed by its hash), so that an earlier run's copy is served with no request to its origin: no check to
  pay for, and a run that works with the origin down. it was in this proposal and came out, since it is a key in
  the config that does nothing until a flag on the command line, and that needs two things beside it before it is
  safe. a run serving such objects has to say so, once, with how old the oldest is, or it comes to depend on an old
  directory without anyone seeing. and there has to be a way to make the next run check them all again (a
  `pats cache refresh` that stamps the directory).
- **a helper file**, should scripts grow lists or tests that several entries share. `egress-when.md` has one,
  `predicates`, and asks of itself whether it is needed. the cache would take whatever answer that reaches, and
  would then need a place for it, which a bare list has not got.
- **the egress audit saying hit or miss**, by a header the cache sets and the egress proxy reads and strips: the one
  place the two would cooperate.
- **`pats init`**: the fetches of a `provision:` and a `build:`.
- **a bound on a directory's size**, and removing what was not used for a while.
- **other stores than a directory** (`cache-backends.md`): one a remote lxd server could keep, one several machines
  share.

## not doing

- **following a redirect**, or storing one. the cache would fetch a host the pair's policy never admitted.
- **anything but `GET`**: git's smart protocol and graphql are `POST`.
- **serving stale** when an origin is down.
- **negative caching**: a `404` stored for a run hides what is published during it.
- **transparent interception.** a tool that does not read the proxy env is not cached.
- **telling the agent.** no header marks a hit.
- **a fallback to direct** when the cache fails.

## open questions

- **lxd and a directory's ownership.** a server that cannot shift a disk device's ids gets no `--cache-dir`, as
  proposed. the other answer is to import the directory when the cache starts and export it at the end, which works on
  any server, a remote one too, and loses a killed run's fetches.
- **the roots an origin is verified by.** one bundle, as proposed, leaves out an origin behind a CA that only a
  sandbox image carries, and `proxy-from-self.md`'s `scratch` image has no system roots at all: the cache then needs a
  bundle handed to it, and that spec's answer (the sandbox image's) does not fit a cache many images share.
- **what no entry covers** has no line in `cache.log`. for an open sandbox it would be the only audit it has, and that
  is the egress proxy's job, not this one's.
- **a fetch nobody waits on** is abandoned. a client that gives up at 99% of a large object wastes it.

## tests

- the walk: each row of the table; a `key` that names nothing and a false `when` each sending the request on; a
  failing `when` and a failing `key` each ending it, with a later entry that would have taken the request not asked; a
  request every entry passes on, forwarded over a terminated connection, counted and without a line.
- the key: a script of one line and of many, the same answer from both; `out.key` called twice or with no string
  each a `bypass`; a `when` that never calls `out.match`; a `when` asked of every reading of a dotted path and
  a `key` of the path as sent; two entries with one `key` sharing an object; an edited `key` finding nothing.
- the entries: a line, a suffix, a port, a url glob and regexp, `except`, a task's entries before its sandbox's,
  every reading of a dotted path, a method prefix refused, a harness host and a bound endpoint refused at load, a
  task's `cache` on a sandbox with none, a mapping with a `match` alone and one with none refused.
- termination: a bare host's https is piped and its http cached; a url entry terminates its host and a bare host entry
  beside it then covers https; a bare host with an `except` or a `when` refused at load, and one with a `key` naming
  its plain http and leaving its https a tunnel; a client without the bundle fails closed; what is not tls on a
  terminated port is piped.
- storing: each rule alone refuses, with its `reason` on the line (a `GET` with a body, a credential, a status,
  `Set-Cookie`, `no-store`, a `Vary`, a body cut short), `private` and `max-age=0` do not, a redirect and an error
  are passed and not stored.
- serving: a `HEAD`, a `Range` and a conditional request from a stored object and from none; nothing added to a hit's
  headers.
- one fetch: twenty requests for one key make one origin request and get the same bytes; the first client gone and the
  rest served; every client gone and nothing stored; a failed fetch fails them all; a head that may not be stored
  (each reason) goes to the first asker alone and the others each ask the origin; another `Accept-Encoding` does not
  wait; a `HEAD`, a `Range` and a conditional request during a fetch.
- credentials: a request with one is neither stored nor served a stored answer, and joins no fetch.
- freshness: within a run an origin that changes is not seen; across runs a `304`, a `304` with a `Set-Cookie`, a
  `200`, a `404`, a `500` and the next request checking again, no validator, an origin down; under a folding `key`
  a request for another url of the object fetched plain and never sent the first one's validators; an object
  checked once is not checked again in the run.
- the store: a cut file is a miss; two caches of one invocation on one directory, one checking an object and the
  other then serving it unchecked; a disk that fills after an object was served, which is served on unchanged;
  `tmp/` emptied at start.
- the hold: two caches asked for one new object at once make one origin request and send the same bytes; the second
  waits and is answered from the directory; the holder killed mid-fetch and the other fetching for itself; a fetch
  that fails and an answer that may not be stored each letting go with nothing in place; two keys held by two
  caches at once, neither waiting on the other.
- the lock: a directory another invocation holds refused at start, and free again once that one is killed; one
  that cannot be written, a `lock` that is a link, each with its own error; `--no-cache` taking none; a `score -N`
  holding one across its runs.
- timings: `ts`, `ms` and `fetch_ms` on each `result`; a hit from a directory carrying the first fetch's time; a
  `bypass` with none.
- the guard: each row of the table, a name that resolves to a private address behind a policy, the cache's own
  loopback.
- scopes: no token and a bad one are `407`; two scopes with different entries on one cache; the token redacted in
  every message.
- each driver: a policy sandbox and an open one reach the cache; an open lxd sandbox reaches it through its acl; the
  bundle reaches a sandbox behind a terminating cache; a cache that dies fails its pairs and starts none; `pats clean`
  takes a dead run's cache; a remote lxd server with `--cache-dir` is refused; a local one writes files the user owns,
  and one that cannot shift is refused; two places in one invocation, each with its cache, and without a directory
  each with its own snapshot.
- lifetimes: the repeats of `-N` share a cache and each has its `cache.log`; `score` stops the cache it started.
- behind a machine proxy: the cache chains through it, and a loopback upstream is still refused.
- sudo: `sudo env` in an lxd sandbox with `sudo: true` shows the proxy variables.
- the record: each `result` in `cache.log`, a pair's totals, the closing line, `pats cache check` giving what the
  cache then does.
- the snap: a pair through a cache under docker and under lxd, and `--cache-dir` outside its reach refused.

## as built

step 1, on branch `cache-proxy`:

- **in**: `cache:` on a sandbox and a task, entries as hosts with an optional `key`; one cache a place under docker,
  podman and lxd, from the proxy image, started before the first pair and stopped at the end; scopes by an hmac
  token; the guard per scope, with pats's egress pool and the cache's own address refused; one fetch for a key
  inside a cache, the object put in place before its first asker's last byte; the store rules, `HEAD`, one range
  and a conditional request from an object; `cache.log` routed into each run dir and each pair's record written once
  the caches' logs are drained; `pats cache run`.
- **departures**: a request that waits on another's fetch gets the object once it is whole, not as it grows. a
  fetch is never abandoned: it runs to its end whoever has gone, and a first asker that stops reading for 30s is
  dropped while the fetch goes on. both are narrower than "what is stored" allows, and `fizz/cache_hold.fizz`
  still holds of them.
  several ranges are answered from the object (net/http's `ServeContent`), not sent to the origin. the record has no
  entries in force or store path yet. the run's closing line and `pats report` say nothing of the cache yet.
- **not yet**: tls termination and url entries (step 2), `--cache-dir`, its lock, the hold across caches and the
  check across runs (step 3), `when` (step 4, the starlark is there), bwrap and the host driver, `pats cache check`
  and `log`, lxd's sudo `env_keep`, a judge's and a step's scopes, the harness-host check at load.
