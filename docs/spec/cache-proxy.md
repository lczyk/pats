# a cache proxy for a run

status: proposed. builds on `chained-egress.md` (the cache is an upstream pats starts itself) and shares its entry
grammar with `docs/egress.md`, `egress-except.md` and `egress-when.md`.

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
        store:
          - .ubuntu.com                               # a host: its plain http, and its https stays a tunnel
          - match: '.ubuntu.com/**/pool/**'           # a url entry: the host's https is terminated too
            immutable: true                           #   and a deb is never checked again
          - 'github.com/*/*/releases/download/**'
          - match: 'release-assets.githubusercontent.com/**'
            key: req.host + req.path                  # the signed query is not part of the object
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

`cache` is a mapping on a sandbox, beside `egress` and independent of it. `store` is its list of entries, in the
grammar an egress `allow` list has:

- **a line**: a host (`archive.ubuntu.com`), a suffix when it starts with a dot (`.ubuntu.com`), with an optional port
  (without one, 80 and 443), and an optional url part, a glob or a `~regexp` over the path, and over the query where
  the entry spells its `?`, as an `allow` reads one.
- **a mapping**: `match`, the entry as a line writes it, with any of `except`, `when`, `key` and `immutable`. a
  mapping that holds a `match` and nothing else is a load error that says to write the line.
- **every entry names its host.** a mapping with no `match` is a load error: `egress-when.md` lets a `when` stand
  alone and be asked about every request, and a cache has no use for an entry that terminates every host.
- **`except`** withholds what its items name, as an allow's does (`egress-except.md`).
- **`when`** is a predicate over the request (`egress-when.md`), and `cache` takes its own `predicates` or
  `predicates-file`, with the meaning and limits that spec gives them. the cache does not read the sandbox's egress
  predicates, nor the other way round. one file may be named by both.
- **a method prefix** is a load error: the cache stores answers to `GET` alone.

an entry is read the closed way, which for a cache is "not cached": it covers a request only when every reading of the
path matches it, as an `allow` admits one. a path that is no text (bytes that are no utf-8, a control character) is
never cached, by a bare host entry either.

- **the first entry that covers a request decides** its key and whether it is immutable. a request an `except`
  withholds goes on to the entries after it.
- **a task may set `cache: {store: [...]}`**, and nothing else under it. its entries go before its sandbox's, for that
  task's pairs. a task with `cache` paired with a sandbox that has none is a load error, as for `egress`.
- **a harness's hosts are never the cache's.** an entry whose host covers a host the harness of an agent using the
  sandbox needs (its `egress.allow`), or an endpoint a key is bound to (`key-proxy.md`), is a load error naming both.
  inference is neither terminated nor stored.

### what is terminated

the rule is the egress proxy's, so there is one to learn:

- **a bare host entry** covers what the cache sees in clear on that host. that is its plain http. the host's https
  stays a tunnel the cache never decrypts.
- **a url entry**, one with a url part or a `when`, is the opt-in to tls termination for its host: the cache presents
  a leaf from its CA on the entry's ports and sees each request. a bare host entry on a host another entry terminates
  then covers its https too.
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
- **`key`** on a mapping entry is a starlark expression that names the object instead. it sees what a `when` sees
  (`req`, `re`, the `predicates`) and gives a string of 1 to 1024 bytes. `req.host + req.path` drops a signed query,
  and `"pool" + req.path` makes one object of a deb whichever mirror served it.
- **an error, or a result that is no such string, means not cached**: the request goes to its origin, the line in
  `cache.log` says `bypass` with `reason: key-error`, and the pair's record counts it.
- **objects named by a `key` are apart from those named by a url**, and apart by expression: the stored name holds a
  hash of the expression and its `predicates`. two entries share an object only when both are written the same, so a
  `key` cannot shadow another entry's object by accident.
- **a wrong `key` serves the wrong bytes**, to every pair. that is the config author's, as a wrong `allow` is, and
  only the author's: an agent picks urls and never a key. a request reaches the cache only once its own pair's policy
  has let it through, so under the default key a hit is always a url the asker was allowed. a `key` is what can cross
  that: one that folds a url one sandbox denies into a url another allows serves the second what the first could not
  fetch, since the key says they are one object. `pats cache check` prints the key, and a `key` that drops part of a
  url is written for hosts where that part does not pick the content.
- **an origin that varies its answer without saying so** (on `Accept`, on `User-Agent`, with no `Vary`) is not for the
  default key: the first asker's answer is everyone's. a `key` names the header in, as
  `req.host + req.path + " " + req.headers.get("accept", ("",))[0]` does, or the host stays out of `store`.
- **a response that varies on `Accept-Encoding`** is stored under the request's value of it beside the key. one that
  varies on anything else is not stored (below).

`when` and `key` come with `egress-when.md`'s starlark in the proxy, in whichever of the two lands it first. until
then a mapping takes `match`, `except` and `immutable`.

### what is stored

a request that carries an `Authorization` or a `Cookie`, or a url with a user in it, is not the cache's at all: it
goes to its origin, is not looked up, joins no fetch, and its answer is not stored (`bypass`, `reason: credentials`).
so an answer fetched without a credential is never what a request with one is given, nor the other way round. those
are the credentials the cache knows. a host that takes one another way (an `X-Api-Key`, a token in the query) answers
per caller without the cache seeing why, and stays out of `store` unless a `key` names that part in.

an answer is stored when all of these hold, and never otherwise:

- the request is a `GET` with no body, covered by an entry, with no credential (above). a `GET` that has a body goes
  to its origin as a request with a credential does.
- the answer is a `200` whose body arrived whole, by its `Content-Length` or its final chunk.
- the answer has no `Set-Cookie`, no `Cache-Control: no-store`, and no `Vary` beyond `Accept-Encoding`.

`Cache-Control: private`, `no-cache` and `max-age`, `Expires` and `Pragma` are not read: freshness is the rule below,
not the origin's.

a stored object answers:

- **a `GET` for its key**, with its status and headers as stored and nothing added: no `Age`, no `Via`, no marker. an
  agent is not told it was served from a cache. the record is `cache.log`. what is stored of a head is what the origin
  said of the object: the headers of one connection (`Connection` and what it names, `Transfer-Encoding`,
  `Keep-Alive`, `Trailer`, the proxy ones) are not kept, trailers are not kept, and each answer is framed anew, with a
  `Content-Length`.
- **a `HEAD`**, from the stored `GET`. with nothing stored it goes to the origin, and a `HEAD` never makes or replaces
  an object, whatever the origin answers.
- **a `Range` request** for one range of bytes (`bytes=a-b`, `a-`, `-n`), as a `206` cut from the stored whole with
  the `Content-Range` and `Content-Length` of the cut and the object's other headers, or a `416` past its end. the
  bytes are the stored ones, so of the encoded form where the origin sent one. several ranges, another unit and an
  `If-Range` go to the origin and are not stored. with nothing stored every `Range` request goes to the origin, and
  its answer is not stored.
- **a conditional request**, by the stored validators as rfc 9110 compares them: `If-None-Match` by the weak
  comparison, and `If-Modified-Since` only without one. the answer is a `304` with the stored validators, or the
  object. with nothing stored it goes on as sent, and only a whole `200` is stored.
- **any other precondition** (`If-Match`, `If-Unmodified-Since`) goes to the origin, and its answer is not stored.

the stored representation is the one the origin sent, encoded as it was: nothing is decoded or recompressed.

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

the snapshot is a cache's. an invocation that uses two places (a docker sandbox and an lxd one) has two caches, and
each freezes and checks for itself: two pairs on two places may be served different bytes for one url, as two runs on
one directory may (below). with `--cache-dir` the two share the directory and what is stored in it, and nothing else.

- **within a run** an object fetched or checked in this run is served as it is until the run ends, whatever its
  headers say. every pair sees one snapshot of an archive.
- **across runs** (`--cache-dir`) an object from an earlier run is checked once, the first time this run asks for it:
  a conditional request with its validators, to the url this request names. that url has just passed its pair's
  policy, where the url an object was first fetched from (kept with it, for the log) may be one this pair is denied,
  when a `key` folds the two. an object stored without a validator is fetched again.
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
- **`immutable: true`** on an entry skips the check: what it covers is served from an earlier run as stored. it is for
  what a url names for good, a pool deb, a blob addressed by its hash. it means nothing without `--cache-dir`.

immutable objects are how a run comes to depend on an old directory without saying so, so it says so:

- **a warning, once a run.** the first time a run serves an immutable object an earlier run stored, pats warns:
  `cache: serving objects marked immutable from ~/pats-cache unchecked (first: <url>, stored 41d ago); pats cache
  refresh makes the next run check them`. it is said once for the run, not per pair, object or place. a run that
  serves none says nothing.
- **the totals.** the run's closing line counts them with the age of the oldest (`... 212 immutable unchecked, oldest
  41d`), and each pair's record counts its own.
- **`pats cache refresh`** makes the next use of every object in a directory a checked one, immutable or not: it
  writes the time into the directory, and an object last checked before it is checked again. one without a validator
  is fetched again. it reads no object and makes no request itself.

### the store

- **within a run** the store is a directory of the run's own, under pats's temp root, removed with the run.
- **`--cache-dir <dir>`** names a directory that outlives it, with `PATS_CACHE_DIR` as its fallback and `--no-cache`
  over both. pats makes it when it is missing. every command that starts a sandbox takes the two flags (`run`,
  `judge`, `score`).
- **one file an object**, its stored head and its body, written beside its place and renamed into it, so a reader sees
  an object whole or not at all. a file that does not read back as an object (cut short, a bad head) is a miss and is
  replaced. pats makes the directory for the user alone (`0700`). an object is opened without following a link, and
  what is there and is no regular file is a miss that is left where it is.
- **two runs may share a directory.** each fetches for itself what the other is still fetching, and the later rename
  wins. no lock is taken: two ci jobs on one directory are the case it is for. the price is that one snapshot a run is
  promised to a run alone on its directory: where another run replaces an object this run already served, this run
  serves the new one from then on.
- **the directory is the user's.** pats adds to it and replaces objects in it, and removes nothing else: there is no
  eviction, `pats clean` does not look at it, and it is emptied by removing it. the closing line says its size.
- **but for what a killed cache left.** fetches in progress are files under `tmp/` in the directory, on its filesystem
  so the rename is one. a cache that starts removes those older than a day: no fetch lasts that long, and a live cache
  of another run is never older.
- **how the cache reaches it** is the driver's: bound into the cache's container under docker and podman, as the
  project and a pair's temp dirs are bound today; a disk device on a local lxd server; the path itself under bwrap and
  the host driver. a daemon that does not see this machine's paths cannot bind them, which holds for every bind pats
  makes.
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
  sandbox there reaches itself, so it goes by the table's row like any private target.

- **behind a machine proxy the cache is in that same position.** what it dials through the machine's proxy is resolved
  there, so the cache checks literal addresses and the direct dials `NO_PROXY` selects, and no more. that is the limit
  `chained-egress.md` states for every sandbox behind a machine proxy today, moved one hop, and not a new one.

### scopes

the cache serves sandboxes with different entries and different reach, and one log has to say which pair asked.

- **a scope** is one sandbox start: its policy and a label (the pair, the judge sample, the step, the preflight).
- **a policy** is what a start may have cached and may reach: the entries (the sandbox's and the task's) with their
  `predicates`, and the guard's row. there is one for each sandbox and task that can meet, all of them known from the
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

- **`cache.log`** in the run dir: one json line per request an entry covered. `pair` (the scope's label), `method`,
  `url`, `key`, `result`, `status`, `bytes`, `ms`, and where they apply `reason`, `immutable` and `stored`, when the
  object was. `result` is one of:
  - `hit`: served from the store.
  - `miss`: fetched and stored.
  - `shared`: served from another request's fetch.
  - `checked`: an earlier run's object, a `304`.
  - `replaced`: an earlier run's object, a `200`.
  - `bypass`: covered and not stored, with a `reason` (`credentials`, `no-store`, `set-cookie`, `vary`, `status`,
    `range`, `incomplete`, `key-error`, `disk-full`).
- **what no entry covers** is counted and has no line.
- **one `cache.log` a run, and none a pair.** pats is its only writer: it reads each cache's log as it arrives and
  appends each line to the `cache.log` of the run its pair belongs to, so two caches of one invocation share a file
  and the repeats of `-N` each have their own. lines from a `judge` or a `score` of a run are appended to that run's.
- **a pair's `metadata.json`** gains a `cache` record: the entries in force, where the store was, and the counts of
  each result, the bytes served from the store and the bytes fetched. pats asks the cache for a scope's totals when
  its sandbox closes, over the driver's exec channel, not the network: a machine cannot always dial its own
  containers.
- **the run's closing line** has the totals, `cache: 412 hits, 3.1 GiB served, 88 fetched`, with the directory's size
  and the immutable count when there is one. `pats report` prints hits and bytes per pair.
- **`egress.log` does not change.** a policy pair's proxy still records every request it let through, whether the
  cache answered it or the origin did.

timings are what this is for and what it skews: the pair that fetches first is slower than the one served from the
store, and a run on a warm directory is faster than one on a cold one. the record is there so a comparison can account
for it, and `--no-cache` is the run that has none.

### commands

```
pats cache run --policy <file> [--dir <dir>] [--listen <addr>] [--ca-cert <pem> --ca-key <pem>] [--log <file>]
               [--allow-private]
pats cache check <sandbox> [--task <name>] [-H 'name: value'] <url>
pats cache log [--run <run>] [<pair-dir>]
pats cache refresh [--cache-dir <dir>]
```

- **`run`** is the cache, and runs without a `pats.yaml`, a sandbox or docker. the policy file is a `cache:` block
  verbatim, and unknown keys are an error. every flag has a `PATS_CACHE_*` fallback, which is how pats configures it.
  it reads its upstream from the proxy env, as `pats egress run` does, prints `listening <addr>` on stderr once the
  port is open, and logs to stdout unless `--log` names a file. with `--policy` it has one scope, that file's, asks
  for no token, and refuses private targets unless `--allow-private` says otherwise. `pats egress ca` makes a CA for
  it. the two compose by hand as they do in a run: `HTTPS_PROXY=http://127.0.0.1:8081 pats egress run ...` filters and
  then caches.
- **`check`** says whether a url would be cached for a sandbox: the entry that covers it, the key, whether its host is
  terminated or tunnelled, whether it is immutable, and each entry that matched and withheld it.
- **`log`** is `cache.log` as a table, for one pair when given its dir.
- **`refresh`** is described under freshness.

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
- `src/sandbox/proxy`: the shared components cut loose from the egress proxy where they are not already.
- a cache package beside it: the store, the key, freshness, the scopes, the log.
- `src/sandbox`: the cache as a run-scoped resource of each driver, its place in `pats clean`'s order, the upstream on
  a start's spec, lxd's sudo rule.
- `internal/eval`: starting and stopping the cache around a run, the scope per start, the totals and the warning.
- `cmd/pats`: `pats cache`, the two flags.
- docs: `docs/egress.md` (a section and the commands), the readme, `pats.example.yaml`.

## in steps

1. plain http: lines and `match` / `except`, the run's own store, docker and lxd, the record. this alone covers the
   archive.
2. termination: the cache's CA and its delivery.
3. `--cache-dir`, the check across runs, `immutable`, `pats cache refresh` and the warning.
4. `when` and `key`, with `egress-when.md`.

## later

- **a `store` expression**: starlark over the request and the answer that may store what the fixed rules refuse, for
  an artefact served with a credential or a `Set-Cookie` that every pair may still share. under a held key
  (`key-proxy.md`) the header is a placeholder that differs per pair, so such an entry keys it out.
- **the egress audit saying hit or miss**, by a header the cache sets and the egress proxy reads and strips: the one
  place the two would cooperate.
- **`pats init`**: the fetches of a `provision:` and a `build:`.
- **a bound on a directory's size**, and removing what was not used for a while.
- **a store native to a place** (a docker volume, an lxd volume), which a remote lxd server could keep.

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
- **`cache` as a mapping.** a bare list reads better for the common case, and the mapping is there for `predicates`.
  one form or both.
- **the roots an origin is verified by.** one bundle, as proposed, leaves out an origin behind a CA that only a
  sandbox image carries, and `proxy-from-self.md`'s `scratch` image has no system roots at all: the cache then needs a
  bundle handed to it, and that spec's answer (the sandbox image's) does not fit a cache many images share.
- **what no entry covers** has no line in `cache.log`. for an open sandbox it would be the only audit it has, and that
  is the egress proxy's job, not this one's.
- **a fetch nobody waits on** is abandoned. a client that gives up at 99% of a large object wastes it.

## tests

- the entries: a line, a suffix, a port, a url glob and regexp, `except`, first match, a task's entries before its
  sandbox's, every reading of a dotted path, a method prefix refused, a harness host and a bound endpoint refused at
  load, a task's `cache` on a sandbox with none.
- termination: a bare host's https is piped and its http cached; a url entry terminates its host and a bare host entry
  beside it then covers https; a client without the bundle fails closed; what is not tls on a terminated port is
  piped.
- storing: each rule alone refuses (a method, a credential, a status, `Set-Cookie`, `no-store`, a `Vary`, a body cut
  short), `private` and `max-age=0` do not, a redirect and an error are passed and not stored.
- serving: a `HEAD`, a `Range` and a conditional request from a stored object and from none; nothing added to a hit's
  headers.
- one fetch: twenty requests for one key make one origin request and get the same bytes; the first client gone and the
  rest served; every client gone and nothing stored; a failed fetch fails them all; a head that may not be stored
  (each reason) goes to the first asker alone and the others each ask the origin; another `Accept-Encoding` does not
  wait; a `HEAD`, a `Range` and a conditional request during a fetch.
- credentials: a request with one is neither stored nor served a stored answer, and joins no fetch.
- freshness: within a run an origin that changes is not seen; across runs a `304`, a `304` with a `Set-Cookie`, a
  `200`, a `404`, a `500`, no validator, an origin down; the check goes to the asking request's url under a folding
  `key`; `immutable` skips the check; `refresh` brings it back; the warning is said once, for the first immutable
  object from an earlier run, and not for one stored this run.
- the store: a cut file is a miss; two caches on one directory; a disk that fills after an object was served, which is
  served on unchanged; old files under `tmp/` removed at start and a young one left.
- the guard: each row of the table, a name that resolves to a private address behind a policy, the cache's own
  loopback.
- scopes: no token and a bad one are `407`; two scopes with different entries on one cache; the token redacted in
  every message.
- each driver: a policy sandbox and an open one reach the cache; an open lxd sandbox reaches it through its acl; the
  bundle reaches a sandbox behind a terminating cache; a cache that dies fails its pairs and starts none; `pats clean`
  takes a dead run's cache; a remote lxd server with `--cache-dir` is refused; a local one writes files the user owns,
  and one that cannot shift is refused; two places in one invocation, each with its cache.
- lifetimes: the repeats of `-N` share a cache and each has its `cache.log`; `score` stops the cache it started.
- behind a machine proxy: the cache chains through it, and a loopback upstream is still refused.
- sudo: `sudo env` in an lxd sandbox with `sudo: true` shows the proxy variables.
- the record: each `result` in `cache.log`, a pair's totals, the closing line, `pats cache check` giving what the
  cache then does.
- the snap: a pair through a cache under docker and under lxd, and `--cache-dir` outside its reach refused.
