# startup sweep of dead runs

a hard-killed run (`kill -9`, oom, closed laptop lid, lost ssh) executes no shutdown cleanup or deferred retries
(`docs/spec/lxd-retry.md`). before preflight, `pats run` and `pats judge` stop the memory- and cpu-holding leftovers
of runs from this machine that are certainly dead (`internal/eval/sweep.go`, `src/sandbox/sweep.go`). everything else
stays for `pats clean`.

## what is swept

- **which runs:** only runs whose local lease (`run-<token>.lease`) and identity (`run-<token>.ident`) files both
  exist in the cache dir, match this process's hostname, boot id, and pid namespace, and whose pid is no longer alive
  (`certainlyDead` in `src/sandbox/sweep.go`). lease age is ignored (a stale lease matching those checks is swept,
  while staleness alone never triggers a sweep). runs from other hosts or users, earlier boots, other namespaces, or
  missing either file are left alone so the sweep never deletes a live run.
- **which places:** only the unique `(driver, remote)` places referenced by the selected pairs' agent sandboxes and
  tasks' or scorers' step sandboxes (`sweepNames`). unused remotes are not queried.
- **what is removed:** resources of kind `sandbox`, `network`, and `acl`, in clean's order (`sandbox` before `network`
  and `acl`). removal stops for a run on the first error so dependent resources are not orphaned; "not found" counts
  as removed. on lxd, a held run's local lease and dead pid take precedence over its fresh server lease, so its
  instance, bridge, and acl are removed immediately through `d.Remove` (with `docs/spec/lxd-retry.md` retries within
  the sweep's context).
- **what stays for `pats clean`:** the lxd `marker` acl (`pats-run-<token>`, which holds the server lease governing
  private aliases and images), lease and identity files (a dead run may have used a place this invocation did not
  list), temp dirs, private aliases and images, and cached images.

`sandbox.Sweep` is separate from `pats clean`'s loop so it shares listing without touching leases, images, or aliases.

## identity file

hostname matching alone is unsafe for an automatic sweep because containers or separate machines sharing a cache dir
can share a hostname, and cloned images can share a machine id.

when a run writes its lease (`src/sandbox/lease.go`), it writes `run-<token>.ident` beside it (`src/sandbox/ident.go`)
containing `<boot-id> <pid-ns>`:

- **linux (`ident_linux.go`):** `/proc/sys/kernel/random/boot_id` and `readlink /proc/self/ns/pid` (`pid:[n]`).
- **macos (`ident_darwin.go`):** `kern.bootsessionuuid` sysctl and `-` (macos has no pid namespaces).
- **other platforms or read failure (`ident_other.go`):** no file is written, so the run is never auto-swept.

a separate file is used rather than a third field in `.lease` because older pats binaries parse everything after the
hostname in `.lease` as the pid, which would break their live-pid check.

`endLease` and `pats clean` remove `.ident` together with `.lease` (naming both in the lease event). `cleanTempIn`
(`src/sandbox/clean.go`) also sweeps orphaned `.ident` files (missing their `.lease`, e.g. left by an older pats) once
older than `--older-than`, or immediately under `-f`.

## execution, locking, and opt-out

- **logging:** prints one `INFO` line per swept run
  (`stopped what run <token> left (its process is gone): <counts>; pats clean removes the rest`), and nothing when
  nothing is removed.
- **non-fatal and bounded:** the entire sweep (including waiting for the lock) runs under a 60s timeout
  (`sweepBound`). a lock timeout, unreachable place, listing error, failed removal, or deadline logs a warning and
  lets the run continue.
- **concurrency:** acquires `machineLock` (`<cache>/projects.lock`) so a sweep and a manual `pats clean` by the same
  user on the same machine never race. across machines sharing an lxd server, concurrent removals of already-dead
  resources are idempotent.
- **`--dry-run`:** takes no lock, removes nothing, and logs what it would stop under `-v`.
- **opt-out:** `PATS_NO_SWEEP=1` skips the sweep without adding a flag to run commands.

## limits

- **reused pids:** a live process reusing a dead run's pid looks alive, so the run's leftovers stay until that process
  exits or `pats clean --run <token>` removes them.
- **earlier boots:** runs from before a reboot are not swept because an earlier boot cannot be distinguished from
  another machine sharing a cache dir without a unique machine id; `pats clean` handles them.
- **live vm clones:** two live clones sharing a cache dir share boot id and pid namespace and are not supported (nor
  by `machineLock`).
- **no watchdog:** cleanup runs on the next `pats run`, `pats judge`, or `pats clean`.
