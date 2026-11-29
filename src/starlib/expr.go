package starlib

import (
	"errors"
	"fmt"
	"strings"

	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// Expr is starlark that gives one value about one thing: an entry's `when`
// or `key`. written as one expression its value is the answer, written over
// several lines it is the body of a function of the thing, and `return`
// gives the answer (docs/spec/egress-when.md). it is compiled once and safe
// to call from many goroutines. a body is indented into its function as
// written, so a string literal that spans lines gains four spaces a line.
type Expr struct {
	Src string
	fn  *starlark.Function
}

// the source an expression or a body is wrapped in. the parameter is the
// only name besides those handed in.
const wrapName = "__entry__"

// CompileExpr checks src and makes it callable with one argument, param. it
// sees param and what is handed in (predeclared), nothing else: no load, no
// def. name is what an error calls it.
func CompileExpr(name, param, src string, predeclared starlark.StringDict) (*Expr, error) {
	if strings.TrimSpace(src) == "" {
		return nil, errors.New("empty")
	}
	body := src
	if _, err := (&syntax.FileOptions{}).ParseExpr(name, src, 0); err == nil {
		body = "return (" + src + "\n)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "def %s(%s):\n", wrapName, param)
	for l := range strings.SplitSeq(strings.TrimRight(body, "\n"), "\n") {
		b.WriteString("    " + l + "\n")
	}
	f, err := (&syntax.FileOptions{}).Parse(name, b.String(), 0)
	if err != nil {
		return nil, unwrapPos(err)
	}
	if err := refuseDefs(f); err != nil {
		return nil, err
	}
	_, prog, err := starlark.SourceProgramOptions(&syntax.FileOptions{}, name, b.String(), predeclared.Has)
	if err != nil {
		return nil, unwrapPos(err)
	}
	th := &starlark.Thread{Name: name}
	th.SetMaxExecutionSteps(1000)
	globals, err := prog.Init(th, predeclared)
	if err != nil {
		return nil, err
	}
	globals.Freeze()
	fn, _ := globals[wrapName].(*starlark.Function)
	if fn == nil {
		return nil, errors.New("no function")
	}
	return &Expr{Src: src, fn: fn}, nil
}

// refuseDefs refuses a def or a load inside the body: the body is one
// function of its own.
func refuseDefs(f *syntax.File) error {
	var err error
	syntax.Walk(f, func(n syntax.Node) bool {
		if err != nil {
			return false
		}
		switch n := n.(type) {
		case *syntax.DefStmt:
			if n.Name.Name != wrapName {
				line, _ := n.Span()
				err = fmt.Errorf("line %d: a def has no place in an expression", line.Line-1)
			}
		case *syntax.LoadStmt:
			err = errors.New("load has no place in an expression")
		}
		return true
	})
	return err
}

// unwrapPos turns a position in the wrapped source back into one in src,
// which begins a line later.
func unwrapPos(err error) error {
	var se syntax.Error
	if errors.As(err, &se) {
		return fmt.Errorf("line %d: %s", max(se.Pos.Line-1, 1), se.Msg)
	}
	return err
}

// Budget bounds the steps spent on one thing across every expression asked
// about it.
type Budget struct {
	PerCall, Total uint64
	spent          uint64
}

// ErrBudget is a call refused or stopped because the budget is spent.
var ErrBudget = errors.New("step budget spent")

// Call runs the expression on arg under b (nil: unbounded but for its own
// bound of a million steps).
func (e *Expr) Call(arg starlark.Value, b *Budget) (starlark.Value, error) {
	limit := uint64(1_000_000)
	if b != nil {
		if b.Total > 0 && b.spent >= b.Total {
			return nil, ErrBudget
		}
		limit = b.PerCall
		if b.Total > 0 && b.Total-b.spent < limit {
			limit = b.Total - b.spent
		}
	}
	th := &starlark.Thread{Name: "entry"}
	th.SetMaxExecutionSteps(limit)
	v, err := starlark.Call(th, e.fn, starlark.Tuple{arg}, nil)
	if b != nil {
		b.spent += th.ExecutionSteps()
	}
	if err != nil {
		var ee *starlark.EvalError
		if errors.As(err, &ee) {
			return nil, errors.New(ee.Msg)
		}
		return nil, err
	}
	return v, nil
}
