# step sandboxes

by default, host steps (`stage`, `prompt-cmd`, `collect`, `score`) run directly on the host machine. setting
`step-sandbox: <sandbox>` on a task or scorer runs those steps inside a sandbox instead, using the same drivers,
images, limits, and egress policies as agent sandboxes.

## configuration and validation

```yaml
sandboxes:
  kind: sandbox
  items:
    agent-box:
      provision: ...
    step-box:
      driver: docker
      egress:
        allow: [api.example.com]

tasks:
  kind: task
  defaults:
    step-sandbox: step-box
    step-env: [DATA_TOKEN]
  items:
    t1:
      stage: ./scripts/stage.sh
      collect: ./scripts/collect.sh
```

- `step-sandbox` and `step-env` are supported on tasks (including vector `defaults` and `dir` task `task.yaml`) and
  scorers (including agent scorers, where they propagate to the judge's own task).
- leaving `step-sandbox` unset runs steps on the host. in a `nohost` build (`build-tags.md`), every task or scorer
  with a host step (`stage`, `prompt-cmd`, `collect`, `score`) must set `step-sandbox`, or config load fails.
- `step-sandbox` may name any configured sandbox except one with `driver: host`.
- `step-env` lists host environment variable names forwarded into the step box when set (empty values are passed;
  only unset variables are skipped, leaving any image or sandbox value intact). validation rules:
  - `step-env` without `step-sandbox` is a load error.
  - names must be valid shell identifiers, must not be `PATS_*`, `PATH`, `HOME`, or shell readonly variables, and
    must not also appear in the item's `env:`.
  - setting `HOME` in the item's `env:` when `step-sandbox` is set is a load error (the box owns `HOME`).
- a sandbox used only as a `step-sandbox` (no agents run in it) has an empty harness set (`harness-images.md`) and
  refuses `max-parallel` (load error).
- `pats init`, `pats clean`, resource `limits`, `sudo`, and `egress` work identically on step sandboxes and agent
  sandboxes.

## network and audits

a step box uses only its own sandbox's `egress:` policy -- never the agent sandbox's or task's egress additions.

- each box starts its own egress proxy when `egress:` is set.
- audit logs:
  - pair boxes write `stage-egress.log` and `collect-egress.log` into a staging directory and move them into the pair
    output directory after the box closes.
  - scorer boxes write per-box audits in their staging dirs; once all scorer boxes close, audits for each step
    sandbox are concatenated into `<runDir>/.steps/score-egress-<sandbox>.log`, replacing any file from a previous
    scoring pass.
- step egress denials are warned separately and are never counted in the agent's `denied_egress` or `blocked_egress`.

## inside the box

paths from the host are bound at their exact host paths so scripts and relative references behave identically inside
and outside a box, with a fresh unused `/workspace` workdir.

- **work tree** (bound read-only): pats walks up from the pats root to the first directory containing `.git` (file or
  directory) strictly below the user's real home (`$SNAP_REAL_HOME` when set, else `$HOME`). if none is found, the
  tree is the pats root itself. placing the pats root at or above real home is a load/start error.
- **masks**: `<pats root>/.pats`, the pats cache directory (`cache-dir.md`), and the legacy cache directory (plus
  their symlink-resolved paths when inside the tree) are hidden from the box -- mounted over with empty writable
  tmpfs on docker, podman (with `notmpcopyup`), and bwrap so the engine can create mountpoints for binds mounted back
  under a masked path (an empty read-only directory cannot take one), and skipped during push on lxd (arriving as
  empty directories).
- **mount ordering and reserved paths**: mounts are sorted parents before children; any bind landing on a reserved
  in-box path (`sandbox.ReservedPaths()`) is refused before starting the box.
- **per-step binds**:
  - `stage` + `prompt-cmd` box: workdir (rw), pair output dir (rw), `PATS_AGENT_HOME` (rw), tree (ro).
  - `collect` box: workdir (rw), pair output dir (rw), tree (ro).
  - `score` box: run dir (ro), tree (ro). for a judge's pair, `PATS_SCORED_DIR` is also bound read-only.
- **visibility probe**: at box start, pats runs a probe checking every mount is reachable (`-x`), the tree probe
  (`pats.yaml` in the config dir if it exists, otherwise the first non-masked entry in the tree) is visible (`-e`),
  shared read-only binds show their first host entry (retried up to 3 times if that entry vanishes concurrently on
  the host), and writable binds show temporary sentinel files on docker, podman, and bwrap (removed before the first
  step; lxd checks reachability only).
- **script execution and `HOME`**: each step script is pushed to `/tmp/pats-step-<rand>/script` (created by the step
  user and removed on exit) and executed via a wrapper with cwd set to the item's defining directory. `HOME` is
  `/tmp/pats-step-home`, created by the step user during box start, with `[safe]
	directory = *` written to
  `$HOME/.gitconfig` under every driver so git accepts read-only host-owned trees.
- **environment precedence** (later wins):
  1. image environment
  2. session and machine-proxy variables
  3. step sandbox `env:`
  4. `step-env` values from the host
  5. item `env:` (task or scorer)
  6. pats-managed variables (`PATS_*`, `HOME`, and `PATH` with `<pats root>/bin` prepended when it exists)

## box lifecycle and process cleanup

- **pair boxes**: a pair opens at most two step boxes -- one before the agent (`stage` and `prompt-cmd`, sharing a
  box so `prompt-cmd` sees what `stage` wrote) and one after (`collect`, opened only after the agent session has
  closed). if `stage` fails, `prompt-cmd` does not run. a failed before-box start, step, or sync is a pair setup
  error and prevents the agent from running; an after-box failure only warns.
- **scorer pool**: `pats score` keeps an idle pool of up to `-j` step boxes per step sandbox for the duration of the
  scoring pass, reusing boxes across pairs and closing the pool when scoring finishes.
- **parallelism, timeouts, and failures**: step boxes do not consume `max-parallel` slots. box start is bounded by
  `setupTimeout` and lxd sync by `syncTimeout`; individual step scripts have no timeout (matching host steps). on
  lxd, `Sync` runs only after the phase's step(s) succeed, so a failed step does not sync back and leaves host
  writable binds untouched; if `Sync` itself fails on a later bind, earlier binds remain updated while the failed
  bind stays untouched (no rollback across binds). on docker, podman, and bwrap, steps write directly through host
  binds, so partial writes from a failed step remain on the host.
- **process cleanup**: on non-root docker, podman, and lxd, the wrapper runs `kill -KILL -1` before returning so
  background processes spawned by a step cannot leak into the next step in a reused box (an lxd image whose `pats`
  user is uid 0 is refused). bwrap runs each exec with `--unshare-pid`, so the kernel reaps all descendants on exit.
  cancelling a step closes the box immediately.
- **preflight**: `pats run` and `pats judge` start each selected step sandbox once (mounting only the tree) and run
  `true` before agent credential checks to catch broken images or mount visibility failures early.

## driver specifics

- **docker and podman**: rootless engines and daemons with `userns-remap` are refused because uid remapping prevents
  matching host file ownership on binds. under the docker snap, bound paths must sit under the user's home directory
  (`docker-snap-paths.md`). podman mounts masks with `notmpcopyup`.
- **lxd**: binds are pushed into the container (and writable binds synced back on close). destinations and masked
  subtrees are emptied before push; existing parent directories receive `a+x` so the step user can traverse them;
  read-only binds are chowned to root with safe read/exec permissions (refusing any read-only bind placed under an
  agent-owned ancestor directory, even with the sticky bit set, or under a group/world-writable non-sticky ancestor);
  symlinked root sources are dereferenced. pushes handle growing or vanishing files and retry up to 3 times on
  shrinking files (`sandbox.ErrChanged`), each try bounded by `setupTimeout`.
- **bwrap**: binds the host paths directly read-only or read-write with tmpfs masks and per-exec pid namespaces.

## recorded provenance

when a task's steps run in a step sandbox, pair `metadata.json` records `"steps": {"sandbox": "<name>", "image":
"<id>"}`. when a scorer's steps run in a step sandbox, `scores.json` records the same under `"steps": {"<scorer>":
...}`. both are omitted for host steps.

## limits

- **no host daemons, host home, or host environment**: no engine socket is passed in (lxd `profiles:` aside), `~/.ssh`,
  `~/.gitconfig`, `~/.netrc` and ssh agent sockets stay outside, and no host environment variables enter beyond
  `step-env` and machine-proxy variables. a `nohost` build cannot run steps that require the host.
- **read-only tree and partial/read-only run dir**: the tree and item directory are read-only; a task step box sees
  only its own pair output dir under `PATS_RUN_DIR`, and a scorer box sees `PATS_RUN_DIR` read-only. an lxd
  `sudo: true` box can still modify its local copy of a read-only bind, never the host copy.
- **symlinks, linked worktrees, and submodules**: absolute symlinks pointing outside the binds break. a linked git
  worktree's `.git` file points to the main checkout outside the bind, so `git` fails there. a pats root inside a
  submodule binds only the submodule, not its superproject.
- **reserved in-box paths**: a host path landing at or under `sandbox.ReservedPaths()` (such as `/workspace`) is
  refused.
- **rootless engines and `userns-remap`**: rootless docker, rootless podman, and docker with `userns-remap` are
  refused as step sandboxes.
- **lxd transfer cost, churn, and special files**: lxd pushes the whole tree (and run dir for scorer boxes) on every
  box start and pulls writable binds on sync, which is slow for large trees or runs; a tree with continuously
  shrinking files can still fail start after 3 attempts; only regular files, directories, and symlinks travel (fifos
  and unix sockets are dropped on sync); a failed sync is not rolled back across binds.
- **lxd read-only copy staleness**: an lxd box sees the tree (and run dir for scorer boxes) as copied at box start;
  pooled scorer boxes reuse those copies, so subsequent host writes are invisible until a new box starts (docker,
  podman, and bwrap mount live host trees).
- **shared filesystem in pooled scorer boxes**: scorers sharing a pooled box share its `/tmp` and `HOME` until the
  pool closes. conversely, `stage` and `collect` do not share a box, so temporary state outside `PATS_WORKDIR` and
  `PATS_OUTPUT_DIR` does not carry between them.
- **leftovers under root, `sudo`, or killed wrappers**: when pats runs as root under docker/podman, when an lxd step
  spawns root processes via `sudo: true`, or when a step kills its own wrapper before cleanup runs, leftover
  processes survive until the box closes (and holding stdout/stderr open keeps the exec waiting). host step children
  that leave their process group (`setsid`) likewise survive.
- **`/home/pats` collision under lxd**: if the host user is named `pats`, projects under `/home/pats` fall under the
  in-box `pats` user's own home and their read-only binds are refused.
- **`max-parallel` counts agents only**: on a sandbox shared by agents and steps, step boxes run on top of
  `max-parallel`.
