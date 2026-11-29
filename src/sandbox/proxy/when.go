package proxy

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"go.starlark.net/starlark"

	"github.com/lczyk/pats/src/starlib"
)

// Req is a request as an entry is asked about it: what the proxy saw, before
// it dropped or rewrote anything. Header is nil where none was seen (a
// decision taken without a request, as `pats egress check` takes one with no
// -H).
type Req struct {
	Host     string
	Port     uint16
	Method   string
	Scheme   string
	Path     string
	RawQuery string
	Header   http.Header
}

// the budgets a when is run under (docs/spec/egress-when.md, errors).
const (
	whenStepsCall    = 100_000
	whenStepsRequest = 1_000_000
	whenErrMax       = 200
)

var whenHanded = starlark.StringDict{"re": starlib.Re}

// compileWhen compiles an entry's when. it sees req and re.
func compileWhen(src string) (*starlib.Expr, error) {
	e, err := starlib.CompileExpr("when", "req", src, whenHanded)
	if err != nil {
		return nil, fmt.Errorf("when: %w", err)
	}
	return e, nil
}

// asked is one request's run of whens: the budget they share, the request's
// decoded parts, and the first failure.
type asked struct {
	budget starlib.Budget
	err    string // "<entry>: <message>", the first that failed
	parts  *reqParts
}

func newAsked() *asked {
	return &asked{budget: starlib.Budget{PerCall: whenStepsCall, Total: whenStepsRequest}}
}

// when asks the entry's when about one reading of the request's path. failed
// says the answer is no answer: an error, a result that is no bool, a budget
// spent. the caller counts it the closed way for where the entry sits.
func (a *asked) when(e Entry, r Req, path string) (yes, failed bool) {
	if a.parts == nil {
		a.parts = &reqParts{r: r}
	}
	v, err := e.when.Call(&reqValue{p: a.parts, path: path}, &a.budget)
	if err == nil {
		b, ok := v.(starlark.Bool)
		if ok {
			return bool(b), false
		}
		err = fmt.Errorf("when gave %s, want True or False", v.Type())
	}
	if a.err == "" {
		msg := err.Error()
		if len(msg) > whenErrMax {
			msg = msg[:whenErrMax]
		}
		a.err = e.Raw + ": " + msg
	}
	return false, true
}

// reqParts is what every reading of one request shares. params and headers
// are decoded once, on first use: an attribute read is one step whatever it
// costs, so a loop over one must not decode the query each time.
type reqParts struct {
	r         Req
	host      starlark.Value
	hostErr   error
	params    *starlark.Dict
	paramsErr error
	headers   *starlark.Dict
	decoded   bool
}

func (p *reqParts) decode() {
	if p.decoded {
		return
	}
	p.decoded = true
	if h, err := NormalizeHost(p.r.Host); err != nil {
		p.hostErr = err
	} else {
		p.host = starlark.String(h)
	}
	if q, err := url.ParseQuery(p.r.RawQuery); err != nil {
		p.paramsErr = fmt.Errorf("req.params: the query does not decode: %v", err)
	} else {
		p.params = multiDict(q)
	}
	h := map[string][]string{}
	for k, vs := range p.r.Header {
		k = strings.ToLower(k)
		if k == "host" || k == "transfer-encoding" {
			continue
		}
		h[k] = append(h[k], vs...)
	}
	p.headers = multiDict(h)
}

// reqValue is `req`: frozen, and the same for every reading but its path.
type reqValue struct {
	p    *reqParts
	path string
}

var reqAttrs = []string{"headers", "host", "method", "params", "path", "port", "query", "scheme"}

func (v *reqValue) String() string        { return "req" }
func (v *reqValue) Type() string          { return "req" }
func (v *reqValue) Freeze()               {}
func (v *reqValue) Truth() starlark.Bool  { return true }
func (v *reqValue) Hash() (uint32, error) { return 0, fmt.Errorf("unhashable: req") }
func (v *reqValue) AttrNames() []string   { return reqAttrs }

func (v *reqValue) Attr(name string) (starlark.Value, error) {
	r := v.p.r
	switch name {
	case "method":
		return starlark.String(strings.ToUpper(r.Method)), nil
	case "scheme":
		return starlark.String(r.Scheme), nil
	case "port":
		return starlark.MakeInt(int(r.Port)), nil
	case "path":
		return starlark.String(v.path), nil
	case "query":
		return starlark.String(r.RawQuery), nil
	}
	v.p.decode()
	switch name {
	case "host":
		return v.p.host, v.p.hostErr
	case "params":
		if v.p.paramsErr != nil {
			return nil, v.p.paramsErr
		}
		return v.p.params, nil
	case "headers":
		return v.p.headers, nil
	}
	return nil, nil
}

// multiDict is a frozen dict from each name to a tuple of its values, in
// order: a repeat is a tuple, since origins disagree on which of two counts.
func multiDict(m map[string][]string) *starlark.Dict {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	d := starlark.NewDict(len(keys))
	for _, k := range keys {
		t := make(starlark.Tuple, len(m[k]))
		for i, s := range m[k] {
			t[i] = starlark.String(s)
		}
		_ = d.SetKey(starlark.String(k), t)
	}
	d.Freeze()
	return d
}

// ReqValue is `req` for q with path as its path, for starlark of another
// proxy's: a cache entry's key.
func ReqValue(q Req) starlark.Value {
	return &reqValue{p: &reqParts{r: q}, path: q.Path}
}
