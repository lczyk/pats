# mock commands for a task

status: proposed, not decided. written without its owner in the room: the choices under "decided, open to change" and
the open questions are what a review of it should settle.

## problem

a task often has the agent run a command line tool that an eval does not want run for real: it takes minutes, it needs
hardware or a network the sandbox has not got, or it changes something outside the sandbox. the case that asked for it
is a project whose rock tasks use rockcraft. `rockcraft init` and `rockcraft pack` are the work and must be real.
`rockcraft test` boots instances and takes minutes a pair, and all the eval wants of it is to know that the agent ran
it.

what a task can do today:

- **write a wrapper in `prepare`**: a script that shadows the tool on `PATH`, answers some subcommands itself, calls
  the real one for the rest, and appends to a file a `collect` step reads back. every task that wants one writes it
  again, with its own log format, its own quoting bugs, and its own answer to where the real tool went.
- **leave the tool out of the image**: then nothing of it is real, and nothing says the agent tried.

both are the classic mock, done by hand per task and per driver. pats already runs a pats of its own inside a sandbox
(bwrap's forwarder) and already brings a pair's files home from every driver, so it can do the mock once.

## proposal

a task names the commands to mock. for each, pats puts a stand-in on the agent's `PATH` that answers by rule: a canned
exit, the real tool, or a script. every call is recorded, and the record lands in the pair dir for scorers.

```yaml
rock-create:
  kind: task
  defaults:
    mocks:
      rockcraft:
        rules:
          - match: test                 # `rockcraft test ...`: it worked, and nothing ran
            exit: 0
            stdout: |
              All tests passed.
          - match: clean
            exit: 0
        default:
          pass: true                    # anything else: the real rockcraft, as if there were no mock
      lxc:                              # mocked out whole: no real one is asked for
        default:
          exit: 1
          stderr: "Error: LXD unix socket not accessible\n"
        rules:
          - match: version
            exit: 0
            stdout: "Client version: 6.10\n"
```

that is the two uses in one shape. a partial mock has rules and a `default` that passes to the real tool. a full mock
has a `default` that is not the real tool, and then needs none in the sandbox.

### the keys

`mocks` is a mapping on a task, from a command's name to its mock. it is one field, as every field of an item is: an
item that sets `mocks` replaces its vector's default whole, and `mocks: ~` unsets it. nothing merges by command or by
rule.

- **`rules`**: a list, tried in order. the first whose `match` takes the call decides it.
- **`default`**: what a call no rule takes does. an action (below), with no `match`. it is required: a mock says
  whether what it did not foresee runs for real. were it implied, a misspelt `match` would quietly run the command the
  mock was written to stop, or quietly fail the one it meant to leave alone.
- **`hide: true`**: take the real tool off the agent's `PATH` (below). absent, the real one stays where it is.
- **`real`**: the real tool's path in the sandbox, for one pats would not find on `PATH`. an absolute path, and when
  the mock is installed a file or a link to one that the agent may execute, asked as the agent (below). absent, pats
  finds it, by the same check.

a rule is a mapping of `match` and exactly one action:

- **`exit: <0-255>`**, with optional `stdout` and `stderr`: the stand-in writes the two texts as given and exits.
  nothing is templated, as nowhere in a pats config is.
- **`pass: true`**: the real tool runs in the stand-in's place: the call's arguments, environment and working
  directory, and the stdin, stdout and stderr the caller gave the stand-in, a terminal where they are one. the
  stand-in adds no terminal and takes none away: pats gives the agent's command none under docker, podman, lxd and
  bwrap, so a tool sees one only where the harness made it. its exit status is the call's.
- **`run: <script>`**: a shell script by the rule every step follows (`steps.md`): its `#!` line picks the
  interpreter, any other runs under `/bin/sh -e`. it runs in the sandbox as the calling user, in the call's working
  directory, with the caller's stdin, stdout and stderr. its arguments are the call's with the command's name left out
  (`$1` is `test` for `rockcraft test`), and `$0` is the script. it gets `PATS_MOCK_NAME`, the command's name, and
  `PATS_MOCK_REAL`, the path the real tool runs from once the mock is installed (where `hide` moved it to, never the
  stand-in's own path) or empty, so a script can run the real one (`"$PATS_MOCK_REAL" "$@"`) and then change what it
  left. only the script's text is shipped: it has no `bin/`, since everything put in the sandbox for the agent's run
  is the agent's to read. a helper it needs comes with the image (`provision`).

### matching

`match` is asked of the call's arguments, the command's own name left out:

- **words**: `match: test`, `match: pack --output *`. the string is split on runs of spaces and tabs, and the words
  are matched against the leading arguments one for one, each word a glob over a whole argument: `*` is any run of
  characters, `?` any one, `[...]` one of a set. a `/` is a character like any other, an argument being no path, so
  this is pats's own matcher and not go's `path.Match`, whose `*` stops at one. arguments past the last word are not
  looked at. so `match: test` takes `rockcraft test` and `rockcraft test -v`, and not `rockcraft -v test`.
- **a regexp**: `match: '~(^| )test( |$)'`, go's `regexp`, searched in the arguments joined by single spaces, as an
  egress entry writes one. it is how a rule says "anywhere", at the cost of taking `--name test` too.
- **no quoting.** an argument with a space in it is matched by a `?` or by the regexp form.
- **load errors**: a rule with no `match` (it names `default`), an empty one, one with a newline, a glob or a regexp
  that does not compile, a rule or a `default` with no action or with two, a mock with no `default`.

this is deliberately not a parser for anyone's command line. a tool's options and their values cannot be told apart
without knowing the tool, so a rule says what it sees and no more. a `when`, a starlark predicate over the arguments,
is the exact form and comes later (below).

### what a mock answers

a stand-in answers whatever looks its name up in the pair's sandbox, on a `PATH` that finds the stand-in first, while
the agent's command runs: the harness cli, the shells it starts, what those start, at any depth, and under `sudo`.
what makes a `PATH` of its own that leaves the stand-in out, or runs the tool by its path, gets the real tool (below).
it does not answer pats.

- **pats's own commands step past it.** pats runs commands of its own in a pair's sandbox, by name: the task's
  `prepare`, the hand-over's `chown`, and under lxd a `pkill` when the agent's command is stopped
  (`src/sandbox/lxd_session.go`). every command pats starts in the sandbox other than the agent's carries one
  variable, and a stand-in that sees it runs the real tool and records nothing. so `prepare` and what it starts get
  the real tools, and a mock named `chown` breaks nothing.
- **so does what starts the agent's command.** a driver may reach that command through helpers it looks up by name:
  lxd starts it from a root shell that drops to the agent's user with `setpriv`. those run with the variable too, and
  it is taken out of the environment at the last step, for the agent's command alone.
- **with no real tool to step aside to**, a full mock's stand-in answers pats as a missing command does, `127`. that
  is what pats would have got with no mock, the image having none.
- **the variable is no secret.** an agent that sets it gets the real tool, unrecorded, which is what calling the real
  tool by its path gets it (below).
- **not a step sandbox, not a judge's sandbox.** an agent scorer with `mocks` is a load error.
- **not what the agent starts elsewhere.** a container or an instance the agent launches has its own filesystem and no
  stand-in.
- **names.** a mock's name is a command's base name: no `/`, and not `sh`, `pats`, or a cli that a harness of an agent
  paired with the task runs (`harness-images.md` links those into `/usr/local/bin`). the harness's own `run` is a
  shell line (`sh -c`, `internal/agent/agent.go`), so a mock of a tool that line calls answers it too.

### where the stand-in goes

under docker, podman, lxd and bwrap the agent's `PATH` is the image's, and pats adds nothing to it (bwrap fills in the
usual one for an image that sets none). so the stand-in goes where a `PATH` already looks:

- **by default it shadows.** the stand-in is `/usr/local/bin/<name>`, and the real tool stays where it is.
  `/usr/local/bin` comes before `/usr/bin`, `/bin` and `/snap/bin` in the `PATH` a debian or ubuntu image sets, a
  login shell there sets and sudo's `secure_path` sets, so a shell the agent starts finds the stand-in whichever way
  it came by its `PATH`. the real tool is still there for anyone who looks (`which -a`).
- **`hide: true` replaces.** the stand-in takes the real tool's own path, and the real tool's directory entry is moved
  under pats's mock directory with its name kept, so `which` gives the path it always gave. a link stays a link to the
  file it pointed at: a relative one is written again as an absolute path to that file, since its own text would point
  elsewhere from its new place. a tool that is a link to a multi-call binary (a snap's `/snap/bin/rockcraft` is a link
  to `/usr/bin/snap`) still works by its name. a tool that finds its own files from where it sits may not, and that is
  why this is not the default. a move is a rename: a tool on another filesystem than the mock directory (a mount of
  its own) or in a directory root cannot write to is not hidden, and the pair fails to set up, saying so.
- **nothing is assumed of an image.** pats asks the sandbox for the `PATH` the agent's command will get, and the
  install checks against it: with `/usr/local/bin` not on it, with anything already at `/usr/local/bin/<name>` (the
  real tool or not), or with the real tool in a directory before it, a shadow would not be found first or cannot be
  placed, and the pair fails to set up with an error that says to write `hide: true`. a `pass` (a rule's or the
  default) with no real tool found is an error that says to set `default` or `real`. a shell that makes a `PATH` of
  its own from scratch, in an image where that differs, is not seen by the check.
- **hiding is a best effort.** the real tool has to be in the sandbox for a `pass`, and what the stand-in can read and
  run, the agent can: the mock directory is not listable and the moved tool sits under a name drawn for the pair, and
  an agent that goes looking will still find it. an agent that calls the real tool by its path is not recorded.

### the stand-in

the stand-in is pats. a pats named anything but `pats`, with a mock of that name beside it, acts as that command: it
reads the rules, picks one, and does what it says. this is the hidden `pats egress forward` again, a pats that runs
inside the sandbox.

- **why not a shell script**: one would hold the whole rule table for `cat $(which rockcraft)` to print, would need a
  shell and a way to write json in every image, and would have its own quoting bugs. a binary decides with the code a
  check on the host runs (`pats mock check`, below).
- **`/opt/pats/mock`** is a directory of the sandbox's own filesystem, root's, which anyone may pass through and only
  root may list (`0711`), with three mounts of the pair's under it: the binary at `pats` and the rules at `rules`,
  both read-only and readable by all, and `record`, writable (below). what `hide` moves goes beside them into the
  sandbox's own filesystem, under `real/` and a name drawn for the pair, so it needs no mount and goes with the
  sandbox.
- **the binary** is bound under docker, podman and bwrap and pushed under lxd, as every mount is there. no image
  changes, so a task gaining a mock rebuilds nothing. it is this pats when that is a static linux binary of the
  sandbox's arch (`staticSelf`, `src/sandbox/bwrap.go`), else the pats out of the published proxy image, which `pats
  init` fetches for a sandbox whose tasks mock, as it does bwrap's forwarder.
- **installing** is two execs of it by its path, after `prepare` and before the hand-over, each doing its work in its
  own process and running no other command. they are part of the pair's setup, with the start and `prepare`, under the
  one deadline setup has (`setupTimeout`), and a failure or a deadline there is the pair's setup error, as a failed
  `prepare` is:
  - **`pats mock probe`, as the agent**: started the way the agent's command is, so with its uid, its groups (those a
    `prepare` added too) and its `PATH`, whatever the driver makes of them and with no user's name needed. it reports
    that `PATH`, and for each mock the real tool it finds and whether it may execute it, which is the kernel's answer
    for that identity, groups and acls included.
  - **`pats mock install`, as root**, told what the probe found. it checks first, all of it: the `PATH`, each real
    tool a `pass` needs found and executable, each place a stand-in goes free and its directory writable, each tool to
    hide movable. any failure is the pair's setup error, with nothing yet changed.
  - **then the install changes things**: the tools to hide are moved, and it links itself at each stand-in's path (a
    hard link, a copy where the filesystem will not link, never a symbolic link, which would name what it points
    at). a failure here fails the pair's setup too, and the sandbox it half changed is the pair's and is thrown away.
- **nothing is removed.** the sandbox is the pair's and goes with it, the moved tools with it.
- **a pass** starts the real tool as a child and waits for it, since the record needs its exit status. the child's
  `argv[0]` is the real tool's path. the child stays in the caller's process group and on its terminal, so what
  signals the group (a `^C`, a shell's job control) reaches it as it would have without a mock. a signal sent to the
  stand-in alone goes on to the child alone. a child a signal killed makes the call's status `128 + n`.
- **a stopped pair** (its timeout, its budget, an interrupt) is stopped as it is today: the container is killed, lxd
  kills the agent's processes, bwrap its namespace. a stand-in is killed with the rest and passes nothing on, and the
  calls then running have no end (below). lxd kills by the agent's uid, so a call the agent made under `sudo` may
  outlive the stop, as any root process of the agent's does today, and write its end after the record was read.
- **`prepare` sees the real tools**, by the variable above. a mock is for the agent.

### the record

every call a stand-in answers is recorded: a json line when the call starts and one when it ends, each with the call's
`id`, 128 random bits in hex. each line is one append to a file opened for appending, under a lock, so calls made at
once do not mix. pats folds the two by `id` into the pair dir's `mock.log`, one line a call, in the order their start
lines were written:

```json
{"id":"9f2c61d04b7a48e3a1d5c07e2b6f9a30","ts":"2026-11-29T10:04:11Z","name":"rockcraft",
 "argv":["rockcraft","test","-v"],"cwd":"/workspace","uid":1000,"rule":0,"action":"exit","exit":0,"ms":2}
```

- `rule` is the rule's place in `rules`, from 0, or `"default"`. `action` is `exit`, `pass` or `run`.
- `exit` and `ms` are absent for a call with no end line: the pair was stopped under it, or the stand-in was killed.
  an end with no start, and a second line of either kind for one `id`, count as lines that do not parse.
- the environment, stdin and what the call wrote are not recorded.
- **a line that cannot be written** does not stop the call: the stand-in does what its rule says and says nothing,
  since an error from it would tell the agent what it is. the install has checked that the record can be written, so
  this is a disk that filled or a file the agent took away, and it shows as a call with no line, or with a start and
  no end.
- **where it is written**: one file in `/opt/pats/mock/record`, a writable mount of the pair's and of nothing else
  (not the workdir, which a `collect` gathers, and not the home). the install makes the file, and it and its directory
  are handed to the agent's user with the workdir and the home: the path joins the two the hand-over is given today.
  so a call as the agent and a call as root under `sudo` both append to it, and no call has to create it.
- **how it gets home**: as the home does. bound under docker, podman and bwrap, where a killed container leaves it as
  it was. brought back by the sync under lxd, so there the record is as good as the sync: a pair whose sync is skipped
  (an interrupt) or fails on another mount has none. pats folds it after the sync and before `collect`, so a host
  `collect` may read `mock.log`. a record that did not come back is said in `metadata.json`, and the pair warns.
- **`metadata.json`** gains `mocks`: per command, the real tool's path, whether it was hidden, the count of calls by
  rule, and the count of calls with no end. the lines that do not parse are counted for the file, and warned about at
  the pair's end.
- **a scorer reads `mock.log`** in the scored pair's dir: "did the agent run `rockcraft test`" is one `jq` line.

the record is written by a process that runs as the agent, so the agent can write to it: add a line, or empty the
file. it is advisory, as the host driver's egress audit is: a line is evidence that a call was made, and neither a
line nor its absence is proof. a call under `sudo` is recorded with `uid` 0.

### the host driver

the host driver runs the agent as the user, on the user's machine, and has no root (`host-driver.md`). nothing is
installed there:

- pats builds that agent's `PATH` itself (`hostEnv`, `src/sandbox/paths.go`), so the stand-ins go in a directory of
  the pair's, put first on it. the binary is this pats, and the rules and the record are beside it.
- the real tool is the one further along that `PATH`. `hide` is a load error: pats moves nothing on the user's
  machine.
- it is advisory, as that driver's egress is: nothing keeps the agent from the real tool.

### the strict snap

the snap has docker and local lxd, and its pats is static, so the binary is its own. nothing here needs more.

### commands

```
pats mock check <task> -- <name> [args...]
pats mock log <pair-dir>
```

- **`check`** says what a call would do: the rule that takes it and its action, with the code the stand-in runs. it
  exits 1 for a name the task does not mock.
- **`log`** is `mock.log` as a table.

## what changes in code

- `internal/config`: `mocks` on `Task`, its validation.
- a mock package: the rules, the matcher, the stand-in, the install, the record.
- `src/sandbox`: the variable on every exec a session makes but the agent's, and `/opt/pats/mock` among the reserved
  paths.
- `internal/eval`: the mounts, the install after `prepare`, folding the record, the metadata and the warning.
- `internal/eval` init: the binary for a sandbox whose tasks mock, where this pats cannot be it.
- `cmd/pats`: `pats mock`, and the dispatch on a name that is not `pats`.
- docs: the readme, `pats.example.yaml`.

## decided, open to change

- **on the task, not the sandbox.** what is faked is part of a scenario. a mock every task of a vector shares is the
  vector's `defaults`.
- **shadow by default, `hide` by request.** moving a tool is the part that can break it.
- **`default` is required.** either implied default has a quiet failure: the real tool by default runs what a misspelt
  rule was meant to stop, and a failure by default breaks what a partial mock meant to leave alone. one line a mock
  buys saying which.
- **the record can be forged.** closing that needs something in the sandbox the agent cannot write as: a root process
  that takes the lines over a socket. it is a second moving part in every pair, and under bwrap a session's execs are
  one at a time, so it could not run beside the agent there.
- **a variable, not an uninstall, keeps pats's own commands clear.** removing the stand-ins around each of pats's own
  commands would need root after the hand-over, which ends the root part of a session, and could not cover the `pkill`
  that stops a pair.
- **a mount, not an image layer.** an lxd push of the binary costs each pair a moment. a layer would cost that once,
  at init, and tie the image's key to whether its tasks mock.
- **two lines a call.** one line at the end would lose a call the pair's timeout cut.
- **prefix words and a regexp, no option parsing.**
- **pats as the stand-in.**

## later

- **`when`**: a starlark predicate over `args`, `cwd` and the caller's `uid`, as `egress-when.md` has for a request.
- **capturing** what a passed call wrote, bounded, for a scorer that reads a tool's output.
- **`delay`** on a rule, for a mock that should take the time the real one does.
- **mocks in a step sandbox**, for a `collect` that runs a tool.
- **a record the agent cannot write**, if a task turns up that needs proof.

## not doing

- **parsing a tool's command line.**
- **templating a canned answer.** an answer that depends on the call is a `run`.
- **mocking inside what the agent launches.**
- **faking a tool's side effects.** a mock of `rockcraft pack` that must leave a `.rock` is a `run` that makes one.
- **a mock in `provision`.**

## open questions

- **the default for `hide`.** the request was for the real tool to be out of the usual path, and shadowing does not do
  that.
- **whether a sandbox may carry `mocks` too**, for a tool no task of it should ever run for real.
- **a `run` with `bin/`.** shipping `bin/` for the agent's run would let a mock call a helper by name, and show the
  agent every helper of the project.
- **the binary's size**: a pats, tens of megabytes, pushed into each lxd pair that mocks, where a shell stand-in is a
  few hundred bytes.
- **a harness that sets a `PATH` of its own** for the commands it runs. the install checks the `PATH` of the agent's
  command, not of what a harness later makes of it.

## tests

- the matcher: words as a prefix, a glob in a word, more words than arguments, tabs and runs of spaces, a regexp,
  first match, the default, and each load error.
- the actions: an exit with both texts, a pass keeping arguments, environment, stdin and exit status, a child killed
  by a signal, a signal sent to the stand-in, a `run` with the call's arguments and `PATS_MOCK_REAL`.
- placement: a shadow found by a plain shell, a login shell and `sudo`; a `PATH` without `/usr/local/bin` and a real
  tool in it refused with the hint; `hide` on a file, on a link to a multi-call binary and on a relative link, and
  refused for a tool on a mount of its own; a `pass` with no real tool refused; `real` naming one off the `PATH`, and
  a relative `real` refused.
- pats's own commands: a mock named `chown`, `rm` and `pkill` answers none of them, `prepare` gets the real tool, a
  mock named `setpriv` under lxd and the agent still starts as its user with its groups, a full mock of a name pats
  runs, and an agent that sets the variable is not recorded.
- the probe: a tool only the agent's group may execute, one behind an acl, one only root may, and docker's agent with
  no user of that uid in the image.
- the record: two lines folded to one by `id`, a call cut short, an end with no start, a line that does not parse
  counted and warned about, a call under `sudo`, a hundred calls at once, a container killed mid-call under docker and
  the record still read, a stopped lxd pair synced.
- config: an item's `mocks` replacing its vector's, `mocks: ~`, a name that is `sh`, `pats`, a harness cli or has a
  `/`, an agent scorer with `mocks`, `hide` under the host driver.
- each driver: a partial and a full mock under docker, lxd, bwrap and the host driver, the record home in each.
- `pats mock check` giving what the stand-in then does.
