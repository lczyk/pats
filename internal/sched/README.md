# sched

a longest-first task scheduler used by `internal/eval` to dispatch `pats run` pairs (see `docs/spec/repeats.md`,
"dispatch order"). it has no dependency on pats: each task carries a key, group, round, index, limit and an opaque
caller value.

## what it does

it queues tasks, estimates each key's runtime and picks which task to start next:

1. keys with no estimate go first (they may be the longest, and running them learns their duration soonest).
2. then the longest estimate.
3. then the lower round, then the lower index.

a key's estimate is the median of its observed durations, or of its primed durations until one is observed. a running
task of that key raises the estimate to at least its elapsed time, and a task's `Limit` caps it. since tasks that
differ only in round share an estimate and group eligibility, lower rounds start before higher ones.

it also tracks concurrency: at most `Slots` tasks run at once, and at most `Caps[group]` per group. a task waiting on
its group cap does not block tasks in other groups. adding a task that is already queued or running is a no-op.

it starts nothing and owns no clock: every ranking call takes the caller's `now`, and durations are whatever the caller
reports (pats reports agent runtime, not setup).

## use

```go
s := sched.New[string, job](sched.Options{Slots: 4, Caps: map[string]int{"gpu": 1}})
s.Prime("build", 9*time.Minute, 11*time.Minute) // prior durations, if any
s.Add(&sched.Task[string, job]{Key: "build", Group: "gpu", Round: 1, Index: 0, Limit: 20 * time.Minute, Value: j})

type result struct {
	t    *sched.Task[string, job]
	took time.Duration
	ok   bool
}
done := make(chan result)
for s.Queued() > 0 || s.Running() > 0 {
	// start all eligible tasks until slots or group caps fill;
	// the next completion makes room.
	for t := s.Peek(now()); t != nil && s.Start(t, now()); t = s.Peek(now()) {
		go func() { took, ok := run(t); done <- result{t, took, ok} }()
	}
	if s.Running() == 0 {
		break // remaining tasks are in a group capped at 0
	}
	r := <-done
	s.Done(r.t, r.took, r.ok)
}
```

- **`Peek(now)`** returns the next runnable task, or nil if no slot is free, the queue is empty, or every queued task
  is blocked by its group cap. the task stays queued, so a caller that decides not to run it (e.g. a budget cap) can
  simply stop asking.
- **`Start(t, at)`** marks `t` running since `at` and removes it from the queue. returns false if `t` is not queued or
  capacity filled in the meantime; launch the task only on true.
- **`Done(t, took, ok)`** releases the slot. when `ok` is true, `took` is recorded for `t.Key` (replacing primed values);
  when false, only the slot is freed (e.g. a task that failed before doing work).
- **`Drop(now)`** clears and returns the remaining queue in dispatch order.
- **`Estimate(t, now)`**, **`Primed(key)`**, **`Queued()`** and **`Running()`** inspect current state.

all methods are safe for concurrent use, though dispatch order is only meaningful when one goroutine drives `Peek` and
`Start`.

## tests

`sched_test.go` uses a fake clock to verify dispatch order, medians, observed durations replacing primed ones, the
running floor, limits, slots, group caps, stray calls, end-to-end simulation, randomised round-ordering checks and
concurrent use under `-race`.
