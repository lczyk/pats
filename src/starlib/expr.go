package starlib

import (
	"errors"
	"fmt"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// Script is starlark of the one style pats takes it in: a body, run top to
// bottom, that defines nothing pats then calls and returns nothing, and says
// what it means by calling what it is handed (`out`). a harness's parse, an
// egress entry's when and a cache entry's key are each one
// (docs/spec/harness-parse.md, egress-when.md, cache-proxy.md). compiled
// once, it is safe to run from many goroutines.
type Script struct {
	Src  string
	prog *starlark.Program
}

// options are a body's: control flow at the top level, a name set twice.
var options = &syntax.FileOptions{TopLevelControl: true, GlobalReassign: true}

// CompileScript checks src: its syntax, that every name it uses is its own or
// one it is handed (names), and that it loads nothing. name is what an error
// calls it.
func CompileScript(name, src string, names ...string) (*Script, error) {
	handed := map[string]bool{}
	for _, n := range names {
		handed[n] = true
	}
	_, prog, err := starlark.SourceProgramOptions(options, name, src, func(n string) bool { return handed[n] })
	if err != nil {
		return nil, err
	}
	if prog.NumLoads() > 0 {
		return nil, errors.New("a script loads nothing")
	}
	return &Script{Src: src, prog: prog}, nil
}

// Budget bounds the steps spent on one thing across every script asked about
// it.
type Budget struct {
	PerCall, Total uint64
	spent          uint64
}

// ErrBudget is a run refused or stopped because the budget is spent.
var ErrBudget = errors.New("step budget spent")

// Run runs the script with what it is handed, under b (nil: a million steps).
// an error is the message alone, without a backtrace.
func (s *Script) Run(handed starlark.StringDict, b *Budget) error {
	limit := uint64(1_000_000)
	if b != nil {
		if b.Total > 0 && b.spent >= b.Total {
			return ErrBudget
		}
		limit = b.PerCall
		if b.Total > 0 && b.Total-b.spent < limit {
			limit = b.Total - b.spent
		}
	}
	th := &starlark.Thread{Name: "script"}
	th.SetMaxExecutionSteps(limit)
	_, err := s.prog.Init(th, handed)
	if b != nil {
		b.spent += th.ExecutionSteps()
	}
	if err != nil {
		var ee *starlark.EvalError
		if errors.As(err, &ee) {
			return errors.New(ee.Msg)
		}
		return err
	}
	return nil
}

// Once is an `out` function a script may call once: the value it was given
// and whether it was called. a second call is an error.
type Once struct {
	Name   string
	Called bool
	Value  starlark.Value
}

// Builtin is the function a script calls, taking one argument.
func (o *Once) Builtin() *starlark.Builtin {
	return starlark.NewBuiltin(o.Name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var v starlark.Value
		if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &v); err != nil {
			return nil, err
		}
		if o.Called {
			return nil, fmt.Errorf("%s: called twice", b.Name())
		}
		o.Called, o.Value = true, v
		return starlark.None, nil
	})
}
