package starlib

import (
	"strings"
	"testing"

	"go.starlark.net/starlark"
)

var handed = starlark.StringDict{"re": Re}

func call(t *testing.T, src string, arg starlark.Value) (starlark.Value, error) {
	t.Helper()
	e, err := CompileExpr("t", "req", src, handed)
	if err != nil {
		t.Fatalf("compile %q: %v", src, err)
	}
	return e.Call(arg, nil)
}

func TestExprAndBodyAgree(t *testing.T) {
	arg := starlark.String("/pool/main/h/hello.deb")
	for _, src := range []string{
		`req.endswith(".deb")`,
		"if req.endswith(\".deb\"):\n    return True\nreturn False",
		"for s in req.split(\"/\"):\n    if s.endswith(\".deb\"):\n        return True\nreturn False",
	} {
		v, err := call(t, src, arg)
		if err != nil || v != starlark.True {
			t.Errorf("%q: got %v, %v", src, v, err)
		}
	}
}

func TestBodyFallsOffItsEnd(t *testing.T) {
	v, err := call(t, "x = 1", starlark.String(""))
	if err != nil || v != starlark.None {
		t.Errorf("got %v, %v, want None", v, err)
	}
}

func TestReIsHanded(t *testing.T) {
	v, err := call(t, `re.search("^/a", req) != None`, starlark.String("/a/b"))
	if err != nil || v != starlark.True {
		t.Errorf("got %v, %v", v, err)
	}
}

func TestCompileRefuses(t *testing.T) {
	for src, want := range map[string]string{
		"":                                   "empty",
		"def f():\n    return 1\nreturn f()": "def",
		`load("x", "y")`:                     "load",
		"nothere(req)":                       "undefined",
		"return (":                           "line",
	} {
		_, err := CompileExpr("t", "req", src, handed)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want an error with %q", src, err, want)
		}
	}
}

func TestBudget(t *testing.T) {
	e, err := CompileExpr("t", "req", "n = 0\nfor i in range(100000):\n    n += 1\nreturn True", handed)
	if err != nil {
		t.Fatal(err)
	}
	b := &Budget{PerCall: 1000, Total: 1500}
	if _, err := e.Call(starlark.None, b); err == nil {
		t.Fatal("a call over its per-call budget passed")
	}
	if _, err := e.Call(starlark.None, b); err == nil {
		t.Fatal("a call past the total passed")
	}
}
