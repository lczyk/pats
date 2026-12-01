package starlib

import (
	"strings"
	"testing"

	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// run runs src with req and an out whose match takes one value, and gives
// that value.
func run(t *testing.T, src string, req starlark.Value) (starlark.Value, bool, error) {
	t.Helper()
	s, err := CompileScript("t", src, "req", "re", "out")
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	m := &Once{Name: "out.match"}
	out := starlarkstruct.FromStringDict(starlark.String("out"), starlark.StringDict{"match": m.Builtin()})
	err = s.Run(starlark.StringDict{"req": req, "re": Re, "out": out}, nil)
	return m.Value, m.Called, err
}

func TestOneLineOrMany(t *testing.T) {
	arg := starlark.String("/pool/main/h/hello.deb")
	for _, src := range []string{
		`out.match(req.endswith(".deb"))`,
		"if req.endswith(\".deb\"):\n    out.match(True)\nelse:\n    out.match(False)",
		"hit = False\nfor s in req.split(\"/\"):\n    if s.endswith(\".deb\"):\n        hit = True\nout.match(hit)",
	} {
		v, called, err := run(t, src, arg)
		if err != nil || !called || v != starlark.True {
			t.Errorf("%q: got %v %v %v", src, v, called, err)
		}
	}
}

func TestNotCalledAndCalledTwice(t *testing.T) {
	_, called, err := run(t, "x = 1", starlark.String(""))
	if err != nil || called {
		t.Errorf("a script that says nothing: %v %v", called, err)
	}
	_, _, err = run(t, "out.match(True)\nout.match(False)", starlark.String(""))
	if err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("twice: %v", err)
	}
}

func TestReIsHanded(t *testing.T) {
	v, _, err := run(t, `out.match(re.search("^/a", req) != None)`, starlark.String("/a/b"))
	if err != nil || v != starlark.True {
		t.Errorf("got %v, %v", v, err)
	}
}

func TestCompileRefuses(t *testing.T) {
	for src, want := range map[string]string{
		`load("x", "y")`: "load",
		"nothere(req)":   "undefined",
		"out.match(":     "got end of file",
	} {
		_, err := CompileScript("t", src, "req", "re", "out")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want an error with %q", src, err, want)
		}
	}
}

func TestBudget(t *testing.T) {
	s, err := CompileScript("t", "n = 0\nfor i in range(100000):\n    n += 1", "req", "re", "out")
	if err != nil {
		t.Fatal(err)
	}
	b := &Budget{PerCall: 1000, Total: 1500}
	if err := s.Run(starlark.StringDict{}, b); err == nil {
		t.Fatal("a run over its per-call budget passed")
	}
	if err := s.Run(starlark.StringDict{}, b); err == nil {
		t.Fatal("a run past the total passed")
	}
}
