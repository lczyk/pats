# other stores for the cache proxy

status: a sketch, not a proposal. **not reviewed.** it was written beside `cache-proxy.md` to check that the cache's
design leaves room for this, and nothing here has been argued through, checked against the code or put to a second
reader. read it as a list of what would have to be decided, not as decisions.

## why

the cache (`cache-proxy.md`) keeps its objects in a directory: the run's own, or one `--cache-dir` names. a
directory is one machine's. it cannot be reached by an lxd server elsewhere, and two ci runners each warm their own.
a store on the network would be shared: a valkey, a postgres, an object store. every runner of a project would then
hit what any of them fetched.

## what is already there

`cache-proxy.md` puts the store behind one seam, and this sketch is what that seam is for. the cache asks six
things of a store:

- **read** an object by its name: its head (status, headers, validators, the url it was fetched from, when it was
  stored, how long the fetch took, the mark of the invocation that last fetched or checked it) and its body, as a
  stream.
- **hold** a name against the other caches of the invocation, while it is fetched or checked. in a directory it is a
  file lock, which the kernel drops for a holder that dies. a store on the network needs a lease that runs out
  instead.
- **put** a whole object in place, unless one with this invocation's mark is there already. the first in wins.
- **mark** an object as checked by this invocation.
- **remove** an object.
- **size**: how much it holds, for the closing line.

two things are kept out of the seam on purpose, and both make a network store easier:

- **a fetch in progress is the cache's own.** it is written to a local file and read from there by every request
  waiting on it. a store only ever sees an object once it is whole, so no store has to serve a file as it grows.
- **the name is a string.** a store needs to know nothing of urls, entries or `key`.

## what a store on the network changes

each of these is open.

- **the lock.** a directory is locked by one invocation at a time, which is what gives a run one snapshot. a shared
  store exists to be used by several at once, so the lock cannot be the answer there. the likely one is versions:
  an object's body is never replaced, a put makes a new version, and an invocation remembers which version of each
  name it first used and reads that one to its end. the seam's "unless one with this mark is there" becomes a
  compare-and-set. old versions then need collecting.
- **reach.** the cache dials the store from where it runs: a container, an lxd instance, the machine. the store's
  address has to be reachable from each, and exempt from the cache's own dial guard, as a machine proxy's is.
- **the credential.** it reaches the cache as its other secrets do, by env, and never an agent: a sandbox behind
  the cache must not be able to read or write the store itself.
- **trust.** whoever can write to the store can feed every run that reads it. a directory is the user's own. a
  shared store is as trusted as everyone with its credential. an object could carry a digest made when it was
  fetched, which catches damage and not a writer who means it.
- **size.** a deb is tens of megabytes and a release tarball can be hundreds. valkey caps a value at 512 MiB and a
  postgres `bytea` at 1 GiB, and neither likes either. a store there would hold bodies in pieces, or hold the heads
  and leave the bodies to an object store. the seam's stream lets a store do either.
- **cost of a miss.** every request an entry covers asks the store first. a store a network hop away adds that hop
  to every miss, and to every hit of a small file, where a directory adds nothing.
- **the snap.** a strict snap has `network`, so a store by address is within reach. one by a unix socket is not.

## how it would be said

a guess: the store is a fact about the machine, as `--cache-dir` is, so it stays off `pats.yaml`.

```
pats run --cache-dir ~/pats-cache                  # a directory, as now
pats run --cache-store valkey://cache.internal:6379
PATS_CACHE_STORE=postgres://... pats run           # the credential by env, never a flag
```

a directory would then be one store among several, and `--cache-dir <dir>` another way of writing it.

## what to keep true in the cache until then

- nothing but the directory's own code touches a path in the store.
- an object is read and written whole through the six calls, and a head is one small record.
- an object's mark and its fetch time live in its head, not in a file beside it.
- the cache holds no long-lived handle on an object's file between requests that a store could not give it.

## open questions

- which stores, and whether any is worth it before a second project wants the cache.
- versions, and who collects them.
- whether bodies and heads want different stores.
- a store that is down: a start error, or a run with the run's own store and a warning.
- whether two places of one invocation, which today share a directory, share a network store the same way.
