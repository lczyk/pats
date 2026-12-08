# preflight overlap and gate

in `pats run`, credential preflights for all distinct selected agents run concurrently with one another and with the setup of the first wave of pairs, behind a single run-wide gate so no agent spends tokens until every preflight has settled.

why overlap: each credential preflight boots a real sandbox behind real egress, and each pair boots its own sandbox afterwards. running preflights serially before pairs stacks two independent startup waits (80-120s to first agent on lxd, plus one serial wait per extra agent). overlapping hides up to the longest preflight behind the first wave's setup and eliminates serial preflight waits across agents.

for how failed preflights are classified, dropped or turned fatal (including `--strict-preflight`), see `preflight-per-agent.md`.

## startup order and the gate

1. **before any pair starts**: image pin resolution (`usePins`), openrouter model check (`model-preflight.md`), dead-run sweep, and step-sandbox preflight (`step-sandbox.md`). step sandboxes stay serial and fatal because they take seconds and pair `stage` steps run inside them.
2. **concurrent launch**: all agent credential preflights launch together alongside the pair dispatcher (and background upstream image checks).
3. **pair setup**: each pair runs `stage`, `prompt-cmd`, sandbox `Start`, in-sandbox `prepare` and `HandOver`, then waits at the single run-wide `preflightGate`.
4. **gate settlement**: once every credential preflight has settled, the gate opens for passing agents' pairs and discards pairs of dropped agents (or all pairs on a fatal preflight failure; see `preflight-per-agent.md`). pairs arriving after settlement pass straight through unless their agent was dropped.

a single run-wide gate -- rather than one gate per agent -- ensures no passing agent starts spending tokens before pats knows whether an invocation failure, an all-agent failure or `--strict-preflight` will abort the whole run.

## timeouts, timings and budget clock

- `setupTimeout` covers sandbox `Start`, `prepare` and `HandOver`, and ends before the gate. task timeouts and per-agent time budgets start after the gate. neither counts time spent waiting at the gate.
- each preflight uses `setupTimeout` for its sandbox start and a 90s timeout (`preflightTimeout`) for its harness check.
- **`timings.gate_s`**: a pair that waited at the gate records its wait duration in `metadata.json` (`timings.gate_s`), included in `timings.total_s` (`report.md`). pairs reaching the gate after it opened omit `gate_s`.
- **run budget clock**: the run budget ledger (`budget.md`) is created before dispatch so pairs are admitted against it, and its wall clock starts when the gate opens cleanly.

## slots and concurrency

- preflights consume neither `-j` slots nor sandbox `max-parallel` slots, so during startup up to `len(agents)` preflight sandboxes run alongside up to `-j` setting-up pairs.
- pairs waiting at the gate hold their slots until the gate settles (nothing else could use a slot while the gate is closed, because no pair can advance past it).

## cleanup on pre-gate failure or interrupt

- because `stage` writes into the run directory before the gate settles, if a run (or any repeat under `--repeat`) ends with zero kept pairs -- for example on a fatal preflight failure or an interrupt before the gate opened -- pats removes the empty run directory (`os.RemoveAll`) so the next run reuses its number and nothing enters run history (`repeats.md`).
- if a pair's setup failed while waiting on preflight, that failure is discarded if the pair's agent is dropped (or the run fails fatally); if the agent passes, the pair records its setup failure as usual.
- external side effects of a `stage` script outside the pair directory and workdir are not undone.

## security boundary (proxy self-test)

an agent's preflight runs `Egress.SelfTest` to prove a proxied sandbox cannot bypass its proxy. while pair sandboxes start and run `prepare` before that proof finishes, `stage` and `prepare` are trusted project scripts; the untrusted agent stays behind the gate until preflight passes. under `key-proxy: true`, pair sandboxes receive only placeholders either way.

preflight cannot be skipped (it also proves proxy egress and avoids discovering dead credentials late in a run) and its sandbox is never reused for a pair (an agent has already run in it).

## output

preflight log lines interleave with pair setup lines through the dispatcher writer, so `preflight: <agent> ok` may appear after a pair's `stage` logs (scripts must not assume `preflight ok` precedes pair setup). on a fatal preflight failure, the error is printed once after the stopped pairs finish, with no verdict line or totals. under `-vv`, a pair waiting at the gate logs `<label> waiting for the preflight`; on a tty, the progress bar marks gated pairs as waiting for preflight rather than running.

## limits

- a fatal preflight failure wastes up to one wave (`-j`) of sandbox starts and `stage` runs (but no agent tokens).
- peak startup sandbox count is `jobs + distinct_agents`; a server sized tightly to `max-parallel` of a heavy sandbox temporarily carries the preflight sandboxes on top.
- `pats judge` runs its preflight serially before judging and does not overlap setup.
