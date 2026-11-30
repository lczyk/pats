# the cache under real runs

status: decided. the first three changes under "built" are in the tree. `store`, tls termination and `when` were
built and then taken out ("decided", next). what is under "proposed" is not built. extends `cache-proxy.md`, whose
steps 1 to 4 this follows.

## decided: plain http and the directory stay, the rest goes

the cache keeps what a third suite showed to carry the gain: a listed host's plain http (step 1) and the directory
kept across runs (step 3), with the fixes below. tls termination and url entries (step 2), `when` (step 4) and
`store` are taken out of the tree. they are in the history, on the commits before
`refactor(cache): no store on an entry`.

- **the third suite** is mason's (`canonical/mason`, `tests/skills`): agents that write chisel slices, each
  fetching apt indexes and debs from the archive over plain http, with `deb-list` and `chisel cut`.
- **its history, replayed.** 65 past runs, 1419 pairs, every request in their egress logs put through the cache's
  rules offline. 118.5 GB came from hosts a `cache:` list of bare hosts covers, 92.5 GB of it apt indexes. a cache
  for the run would have kept 74% of those bytes from being fetched again (80% in runs of more than twenty pairs,
  39% in runs of two to five), and a kept directory 94%. in wall time that is about 10% of a pair (the median pair
  9%, one in ten 25% or more).
- **three runs of it**, nine pairs each: 449 MB from the archive with no cache, 183 MB with a new directory, 5 MB
  with the directory again. the pairs' time on archive requests went from 349s to 16s, of 1841s of pair time, and
  the time the model took did not move. the whole of the pair time fell to 926s in the third run, which one run
  of each cannot pin on the cache alone.
- **the other two suites** (below) used what was taken out. it worked, and it saved bytes: none from npm on a
  later run, 30 MB of 319 MB for the nine tools. it saved no time in either, and it is where the machinery is: a
  CA and its delivery, a tls server in the cache, three scripts on an entry, and both faults that only a real run
  found (1 and 2 below) sat in or beside it.
- **what this gives up**: https origins (npm, pypi, crates, github), which a config can no longer list.
- **what of "proposed" still stands**: 3 (only a full disk stops the storing), 5 (a reason for a silent origin)
  and 7 (a credential in another header). 1, 2, 4 and 6 are about https or http/2 and fall with termination.

the rest of this document is as it was written before that decision.

## how it was tried

steps 1 to 4 were tested by unit tests and by one `curl` in a sandbox. two suites then ran the cache as a run would,
each three times: with `--no-cache`, with a new `--cache-dir`, and with that directory again.

- **agents**: two haiku agents and one sonnet on the keyless claude harness, two tasks that each make a small node
  project and install its packages with npm. six pairs, `-j 6`, a url entry on `registry.npmjs.org`.
- **tools**: a harness that runs its prompt as a shell script, two agents on it, and nine tasks that each run one
  tool as it is used: `npm install`, `pip download`, `cargo fetch`, `go get`, `apt-get update` and `download`,
  `snap download`, `flatpak install`, `gem fetch`, and `curl` at eleven other urls (github release assets, raw files
  and tarballs, maven central, alpine, nodejs, rust, hugging face, homebrew). eighteen pairs, `-j 9`. each task
  prints a sha256 of what it fetched, so a run with the cache is compared with one without.

every number below is from these runs, on docker desktop for macos. nothing here ran on lxd, on podman, or with two
places on one directory.

## what the runs showed

1. **every request dialled its origin anew.** the cache cloned a client's request to make its own, and with it the
   client's `Connection: close`. go's transport reads that as "this request gets a connection of its own": under
   http/2 it marks the connection not to be reused. six `npm install`s made 806 requests on 806 connections. npm's
   cdn answered nothing on some of them, so the fetch waited out `fetchIdle` (60s) and failed, and every request
   waiting on it waited too. installs that take 45s took 80s to 550s, and two of six failed. in the agents suite
   the pairs' connections to `api.anthropic.com` failed at the same time, every pair hit its time budget, and the
   next run failed its preflight. that last part fits the cdn throttling the address both hosts are reached from. it
   was seen and not proven.
2. **the store refused its own directory.** under docker desktop a bind-mounted directory's owner is reported to
   the process that asks, and at times as root for a directory that is the user's. `realDir` took that for another
   user's directory. the commit of the object in flight failed, its client's download was cut, and the cache stored
   nothing more for the run, with `reason: disk-full`. two of five runs with a cache directory hit it.
3. **nothing said why.** a failed fetch's line said `dial` for an origin that had been silent, and a failed write
   said `disk-full` for a directory it would not trust. the error itself was in neither `cache.log` nor the run's
   output: pats drops what a cache writes to stderr.
4. **the fixed rules keep out whole registries.** every answer of `registry.npmjs.org` and `repo1.maven.org`
   carries their cdn's `Set-Cookie`. an npm packument and a `pypi.org/simple/` page carry `Vary: Accept`. of 795
   requests to npm in one run, 768 were `bypass/set-cookie` and the directory held nothing.
5. **some origins answer no check.** `files.pythonhosted.org` answers a conditional request with a whole `200`,
   whatever the validator. go's `@v/list` and the snap store's api carry no validator. each is fetched again in
   every run (`replaced`).
6. **a signed url is a new url every run.** a github release asset redirects to
   `release-assets.githubusercontent.com/<path>?<signature>`, and the signature differs each time. a `key` over the
   path makes the pairs of one run share it. across runs the asking url is never the one the object came from, so
   it is never checked and always fetched again.
7. **a tool that reads the system trust store fails on a terminated host.** flatpak (ostree over libcurl) reads
   `/etc/ssl/certs/ca-certificates.crt` and none of the variables pats sets, and gets a certificate error. that file
   is a read-only mount under docker desktop, so a task's `prepare` cannot add the CA either. the egress proxy's
   own termination has the same limit.
8. **the cache saves bytes, and little time.** in the tools suite a run asks for about 319 MB. with a new directory
   159 MB of it comes from an origin, and 30 MB with the directory again. the tasks take the same time in all
   three, within a few seconds: the network here is fast, and a later run still makes one request per object to
   check it.

the sha256s of what the tools fetched are the same with and without the cache, in every run, for every task but
flatpak (7).

## built

### one connection to an origin

the request the cache sends has `Close` unset: a client's wish for its own connection is not the cache's for the
origin's. it is a hop-by-hop matter, as the `Connection` header the cache already strips is. the same six installs
then made 834 requests on one connection, with no stall, in 46s to 48s each.

### the store's directories

a store directory owned by root is taken as the cache's own. the check exists so that another user of the machine
cannot swap a directory under the cache. another user cannot make a directory root owns, and one that root made
is root's to have made. a directory of any third user is refused as before, and the mode check (no write for group
or others) is unchanged. pats's own checks of the directory, and of the file a cache writes at start, are made on
the host, which reports the owner as it is, and are unchanged.

### `error` on a line

a `cache.log` line carries `error` where the cache has an error to show: what a failed fetch's origin said, and
what the store said at the write that stopped the storing. it is cut to 200 bytes. an origin silent for `fetchIdle`
says `no answer from the origin in 1m0s` in place of the transport's `context canceled`. the line's `reason` is
unchanged (see "proposed", 5). the text is the transport's or the store's: an address, a host name, a path in the
store. it does not carry the request's url, and a machine proxy's url in it is redacted where it is made
(`proxy.Redact`). the line's own `url` already holds the whole url, a signed query included, as before.

### `store` on an entry

built, and then taken out (see "decided").

`cache-proxy.md` kept this for later: the third question after which requests (`match`, `when`) and as what
(`key`), may this answer be kept.

```yaml
cache:
  - match: 'registry.npmjs.org/**'
    key: out.key(req.host + req.path + " " + req.headers.get("accept", ("",))[0])
    store: out.store(True)
```

- **the script** is starlark, as `when` and `key` are, handed `req`, `resp`, `re` and `out`. `resp.status` is the
  answer's status and `resp.headers` its headers, lower-cased names to a tuple of values, as `req.headers` is. it
  calls `out.store(<bool>)`.
- **when it is asked.** once the answer's head is in, and only about an answer that is a whole `200` with no
  trailer. no script makes the cache keep another status, a trailer, or a body cut short.
- **`True`** keeps the answer past a `Set-Cookie`, a `no-store` or a `Vary`.
- **`False`** keeps out an answer the fixed rules would keep: `bypass`, `reason: store`.
- **no call** leaves the fixed rules as they are, so a script may speak only for the answers it knows.
- **a failure** (an error, two calls, a value that is no bool, the budget spent) keeps nothing: `bypass`,
  `reason: store-error`.
- **the budget** is the request's: one for every `when`, `key` and `store` asked about it.
- **a `Set-Cookie` is never stored.** the first asker gets the answer as the origin sent it, cookie and all. the
  object is kept without it, so no later request is handed another's cookie.
- **a `Vary` needs a `key`.** an answer kept past `Vary: Accept` under the default key is the first asker's variant
  for everyone. the entry names the header in its `key`, as above. this is the config author's to get right, as a
  `key` is.
- **at a check** a `304` is asked about in the same way, with the status the object would be stored under (`200`)
  and the `304`'s headers. without that a cdn's cookie on the `304` would remove the object in every run.
- **what an entry may carry it on**: any entry, a bare host too, since the cache reads a bare host's plain http.
- **it decides what is kept, not what is served.** the store is one for every scope with the same reach, in a
  cache and across the caches on a directory. an object one scope's entry kept is a hit for another scope whose
  entry covers the same url under the same key, whatever that scope's own `store` would have said. two scopes
  that must not share an answer need keys that differ, as before `store`.
- **a waiting request** is answered from the object, so it gets no cookie either.

not built of the original sketch: a request that carries `Authorization` or `Cookie` still passes by before any
fetch, so `store` is never asked about one.

the agents suite with this entry: with a new directory 139 objects (41 MB) were fetched once and 677 requests
(201 MB) answered from the store, and with the directory again 139 checks, each a `304`, and nothing fetched.

## proposed

none of this is built. each changes something `cache-proxy.md` decided, so each is a decision and not a fix.

### 1. an `immutable` object is served without a check

- **problem.** (5) and (8): every object of an earlier run costs a request, and an origin that answers no check
  costs the whole object again. `files.pythonhosted.org`, `static.crates.io` and npm's tarballs all say
  `Cache-Control: immutable` with a `max-age` of a year or more.
- **proposal.** an object whose stored head says `immutable`, and whose `max-age` has not run out since it was
  stored or last checked, is served in a later run with no request to its origin. its result is `hit`, and its
  mark is set as a check sets it.
- **what it gives up.** `cache-proxy.md` holds that every object is checked, so that no run serves from an old
  directory without its origin having agreed. here the origin agreed ahead, for a time it named.
- **what has to come with it**, as `cache-proxy.md` says of objects that are never checked: the run says once how
  many objects it served unchecked and how old the oldest is, and there is a way to have the next run check them
  all (a flag on `run`, or the `pats cache refresh` sketched there).
- **an object's age** is the `Age` its answer carried when stored, plus the time since it was stored or last
  checked, by the cache's clock. `must-revalidate`, `no-cache` or `s-maxage=0` beside `immutable` mean it is
  checked as now.
- **what it costs.** a file its origin withdrew (a yanked release) is served until its `max-age` runs out or
  someone asks for a refresh. that is what `immutable` says, and it is why this is asked for and not the default.
- **open.** where it is asked for: a flag on `run` (`--cache-trust-immutable`), or a key on the entry. whether
  `max-age` alone, with no `immutable`, should ever count. it should not: `max-age` is read by nothing else here.

### 2. a check may go to the asking url when only its query differs

- **problem.** (6).
- **proposal.** today a check is made only when the asking url is the one the object came from. an entry may say
  that its origin's check holds across queries (`check: path`, beside its `key`). the check is then also made when
  the two urls differ in their query alone (same scheme, host, port and path). the conditional request goes to the
  asking url, with the stored validators, and a `304` puts the asking url in the object's record.
- **why it holds.** the request still goes only to a url a pair asked for, and the origin vouching is the one the
  object came from, at the same path.
- **what it risks, and why it is asked for.** a `304` is the asking url's word that what it serves now has that
  validator. two resources whose validators are weak, or made from a size and a time, can agree by accident. a
  `key` that leaves the query out says the query does not pick the content for serving, and does not say the
  origin's validators mean the same under every query. so the `key` alone does not turn this on.

### 3. only a full disk stops the storing

- **problem.** (2): any error at a write is taken for a full disk, stops the storing for the run and cuts the
  download in flight. `cache-proxy.md` also says a full disk "is said once", and nothing says it.
- **proposal.** `ENOSPC` and `EDQUOT` are a full disk, as now. any other error at a write is that request's alone:
  `bypass`, `reason: store-failed`, with `error`, and the next request tries again. pats prints a `WARN` the first
  time either happens in a run, with the error.
- **a write that fails after bytes were sent** still cuts its request, as now. the bytes cannot be taken back, and
  a client handed the rest would hold a whole object the directory has not, which another request may then fetch
  as different bytes. only a failure before the first byte (the create) can pass the answer on whole.
- **an error that will not go away** (`EROFS`, `EACCES`) fails on every request. each costs a create that fails
  and its answer comes from its origin, as with no cache. it is said once.
- **open.** whether to cut at all could be asked again of the rule's fizz model (`fizz/cache_hold.fizz`). not here.

### 4. a dead connection is found out

- **problem.** (1): once a connection stops answering, go's http/2 client cannot tell. the request waits out
  `fetchIdle`, and so does every request waiting on it.
- **proposal.** the upstream transport pings a connection it has heard nothing from for 15s and drops it after 5s
  more (`HTTP2.SendPingTimeout`, `HTTP2.PingTimeout`). a `GET` whose connection is dropped before any byte of its
  answer, head included, is made once more.
- **what it does not cover.** an origin whose connection is alive and whose handler says nothing answers the ping.
  that fetch still waits out `fetchIdle`. in (1) the connections answered nothing at all, not a settings
  acknowledgement, which a ping finds.
- **open.** whether the same goes for the egress proxy's transport, which is built by the same function. it
  should: one function, one behaviour.

### 5. a reason for a silent origin

- **problem.** (3): a fetch ended by `fetchIdle` is `failed` with `reason: dial`, and nothing was dialled.
- **proposal.** `reason: silent`. `cache-proxy.md` takes a failed fetch's reasons from the egress audit, which has
  none for this, so it is a new one for both or for the cache alone. it goes in the reasons `cache-proxy.md` lists,
  and whatever reads a line's reason (the pair's `cache` record counts results only, so nothing else today).

### 6. the system trust store

- **problem.** (7).
- **proposal.** none yet. the bundle pats makes would have to be where such a tool reads it. pats hands it over by
  variables on every driver, and under docker desktop the path itself is taken. until then a host such a tool
  reaches over https stays a bare entry: its https is a tunnel and is not cached, its plain http still is. the docs
  should say so beside the note on tools that pin certificates.

### 7. a credential in another header

found by review, not by a run, and older than this change.

- **problem.** a request with `Authorization` or `Cookie` passes the cache by. one with `X-Api-Key`,
  `PRIVATE-TOKEN` or any other header an origin takes a credential in does not. `Cache-Control: private` is not
  read. so an entry that covers such an origin keeps the answer to one pair's credential and serves it to the next
  pair. under the key proxy (`key-proxy.md`) the header is a placeholder that differs for each pair, and the answer
  is still one object.
- **proposal.** the fixed rules read `private` as they read `no-store`: not kept. the headers a harness's
  `auth-bind` names pass the cache by, as `Authorization` does. an entry's `store` may keep such an answer, and
  then says so in the config.
- **open.** whether a list of well-known credential headers belongs in the fixed rules beside the bound ones.

## what was not changed

- **a redirect is not stored**, as `cache-proxy.md` decides. `crates.io/api/v1/crates/*/download` and a github
  release url cost one request each, every time.
- **`private` and `max-age` are not read**, but for (1) above if it is taken.

## entries that worked

of these only the apt row is a config the cache still takes: the others need termination.

from the tools suite. "checked" is whether a later run's check got a `304`.

| for | entry | checked |
|---|---|---|
| npm | `registry.npmjs.org/**` with the `key` and `store` above | yes |
| pip, the index | `pypi.org/simple/**` with the same `key` and `store` | yes |
| pip, the files | `files.pythonhosted.org/**` | no (5) |
| cargo | `index.crates.io/**`, `static.crates.io/**` | yes |
| go | `proxy.golang.org/**`, `sum.golang.org/**` | yes, but `@v/list` |
| apt | `archive.ubuntu.com`, `ports.ubuntu.com`, `security.ubuntu.com` | yes |
| rubygems | `rubygems.org/**`, `index.rubygems.org/**` | yes |
| snaps | `api.snapcraft.io/**`, `.cdn.snapcraftcontent.com/**` keyed by its path | the snaps yes, the api no |
| github release assets | `release-assets.githubusercontent.com/**` keyed by its path | no (6) |
| maven central | `repo1.maven.org/**` with `store: out.store(True)` | yes |
| flatpak | none: `dl.flathub.org` has to stay a bare host | (7) |

## tests

- **one connection**: an origin that counts its connections, five requests each with `Connection: close`, one
  connection. it fails with `Close` left as cloned.
- **the directory's owner**: the rule itself, for the cache's own uid, root and a third.
- **`error`**: an origin gone at a check, and one that never answers.
- **`store`**: kept past a cookie, which the first asker gets and the second does not; a status is not kept whatever
  it says; no call is the fixed rules; `False` refuses; each failure keeps nothing; kept past `Vary: Accept` with a
  `key` that names it, one object for each `Accept`, and refused without the `store`; across runs a `304` with a
  cookie is `checked`; the yaml reads and writes it.
- **`store`, further**: a request waiting on a kept fetch gets the object and no cookie; a `store` after enough
  `when`s spends what they left of the request's budget and fails, where a budget of its own would not.
- **not tested**: `store` under two caches on one directory, and two scopes with different `store`s on one url.
