package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lczyk/assert"
	"github.com/lczyk/assert/require"
	"gopkg.in/yaml.v3"
)

func whenRule(t *testing.T, allow, deny []RawEntry) Rule {
	t.Helper()
	r, err := ParseRawRule(false, allow, deny)
	require.NoError(t, err)
	return r
}

func ask(r Rule, path, query string, h http.Header) Verdict {
	return r.DecideReq(Req{Host: "github.com", Port: 443, Method: "GET", Scheme: "https", Path: path, RawQuery: query, Header: h})
}

func TestWhenNarrowsADeny(t *testing.T) {
	r := whenRule(t, Lines("github.com"), []RawEntry{{
		Match: "github.com/search**",
		When:  `out.match(any([a in v.lower() for vs in req.params.values() for v in vs for a in ["answers"]]))`,
	}})
	assert.That(t, !ask(r, "/search", "q=repo%3Ax%2FANSWERS", nil).Allowed, "a decoded query that names the answers")
	assert.That(t, ask(r, "/search", "q=chisel", nil).Allowed, "one that does not")
	assert.That(t, ask(r, "/other", "q=answers", nil).Allowed, "a path the match does not take: the when is not asked")
}

func TestWhenNarrowsAnAllow(t *testing.T) {
	r := whenRule(t, []RawEntry{{
		Match: "github.com/**",
		When:  `out.match(req.headers.get("user-agent", ("",))[0].startswith("git/"))`,
	}}, nil)
	assert.That(t, ask(r, "/x", "", http.Header{"User-Agent": {"git/2.45"}}).Allowed, "git")
	v := ask(r, "/x", "", http.Header{"User-Agent": {"curl/8"}})
	assert.That(t, !v.Allowed && v.Reason == "url-not-allowed", "%+v", v)
}

func TestWhenAsABody(t *testing.T) {
	r := whenRule(t, nil, []RawEntry{{
		Match: "github.com/**",
		When:  "hit = False\nfor values in req.params.values():\n    for v in values:\n        if \"answers\" in v:\n            hit = True\nout.match(hit)",
	}})
	assert.That(t, !ask(r, "/s", "a=1&b=answers", nil).Allowed, "taken")
	assert.That(t, ask(r, "/s", "a=1", nil).Rule == "default", "not taken")
}

// a deny takes when one reading satisfies both; an allow admits when every
// reading does.
func TestWhenReadings(t *testing.T) {
	deny := whenRule(t, Lines("github.com"), []RawEntry{{Match: "github.com/**", When: `out.match(req.path == "/private")`}})
	assert.That(t, !ask(deny, "/public/../private", "", nil).Allowed, "the resolved reading is asked")

	allow := whenRule(t, []RawEntry{{Match: "github.com/**", When: `out.match(req.path.startswith("/public/"))`}}, nil)
	assert.That(t, ask(allow, "/public/x", "", nil).Allowed, "every reading public")
	assert.That(t, !ask(allow, "/public/../private", "", nil).Allowed, "one reading is not")
}

// a failing when counts the closed way for where it sits, closes its entry
// and not the request, and is reported.
func TestWhenErrors(t *testing.T) {
	deny := whenRule(t, Lines("github.com"), []RawEntry{{Match: "github.com/**", When: `out.match(req.params["x"][0] == "y")`}})
	v := ask(deny, "/a", "", nil)
	assert.That(t, !v.Allowed && v.Reason == "when-error", "%+v", v)
	assert.ContainsString(t, v.WhenError, "github.com/**: ")

	allow := whenRule(t, []RawEntry{
		{Match: "github.com/**", When: `out.match(1)`},
		{Match: "github.com/ok/**"},
	}, nil)
	v = ask(allow, "/ok/x", "", nil)
	assert.That(t, v.Allowed && v.Rule == "github.com/ok/**", "another allow still admits: %+v", v)
	assert.ContainsString(t, v.WhenError, "want True or False")

	v = ask(allow, "/no", "", nil)
	assert.That(t, !v.Allowed, "%+v", v)

	bad := whenRule(t, []RawEntry{{Match: "github.com/**", When: `out.match(len(req.params) > 0)`}}, nil)
	v = ask(bad, "/x", "a=%zz", nil)
	assert.That(t, !v.Allowed, "a query that does not decode closes the entry: %+v", v)

	loop := whenRule(t, []RawEntry{{Match: "github.com/**", When: "n = 0\nfor i in range(1000000):\n    n += 1\nout.match(True)"}}, nil)
	v = ask(loop, "/x", "", nil)
	assert.That(t, !v.Allowed && strings.Contains(v.WhenError, "github.com/**"), "%+v", v)
}

func TestWhenAtLoad(t *testing.T) {
	for _, tc := range []struct {
		raw  RawEntry
		want string
	}{
		{RawEntry{Match: "github.com", When: "out.match(True)"}, "a when needs a url entry"},
		{RawEntry{Match: "github.com/**", When: "nothere"}, "undefined"},
		{RawEntry{Match: "github.com/**", When: "out.match("}, "when: "},
		{RawEntry{Match: "github.com/**", When: "load(\"x\", \"y\")"}, "load"},
	} {
		_, err := ParseRawEntry(tc.raw, false)
		assert.Error(t, err, tc.want, tc.raw.When)
	}
}

func TestWhenHeaders(t *testing.T) {
	r := whenRule(t, []RawEntry{{
		Match: "github.com/**",
		When:  `out.match(len(req.headers.get("x-a", ())) == 2 and "host" not in req.headers and req.method == "GET" and req.scheme == "https" and req.port == 443 and req.host == "github.com")`,
	}}, nil)
	h := http.Header{"X-A": {"1", "2"}, "Host": {"evil"}}
	assert.That(t, ask(r, "/x", "", h).Allowed, "%+v", ask(r, "/x", "", h))
}

func TestWhenRoundTrips(t *testing.T) {
	in := Policy{Deny: []RawEntry{
		{Match: "github.com/**", When: `out.match(req.method == "POST")`},
		{Match: "github.com/x/**", Except: []string{"/x/ok"}, When: "if req.port == 443:\n    out.match(True)\nelse:\n    out.match(False)\n"},
	}}
	y, err := yaml.Marshal(in)
	require.NoError(t, err)
	fromYAML, err := ParsePolicy(y)
	require.NoError(t, err)
	j, err := json.Marshal(in)
	require.NoError(t, err)
	var fromJSON Policy
	require.NoError(t, json.Unmarshal(j, &fromJSON))
	for name, out := range map[string]Policy{"yaml": fromYAML, "json": fromJSON} {
		for i := range in.Deny {
			assert.That(t, out.Deny[i].Same(in.Deny[i]), "%s %d: %+v", name, i, out.Deny[i])
		}
		_, err := out.Rule()
		require.NoError(t, err, name)
	}
	assert.That(t, fromYAML.NeedsCA(), "a when terminates its host")
}

// a request seen in clear reaches its whens with its headers, and a failure
// is on its audit line, the verdict the rest of the policy gives standing.
func TestWhenThroughTheProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	uhost := strings.TrimPrefix(upstream.URL, "http://")

	r := whenRule(t, Lines(uhost), []RawEntry{
		{Match: uhost + "/**", When: `out.match(req.headers.get("x-answers", ("",))[0] == "yes")`},
		{Match: uhost + "/broken/**", When: `out.match(req.params["missing"])`},
	})
	var audit auditBuf
	p := &Proxy{Rule: r, Audit: &audit, Dial: looseDial}
	srv := httptest.NewServer(p)
	defer srv.Close()
	proxyURL, _ := url.Parse(srv.URL)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	get := func(path string, h map[string]string) int {
		req, _ := http.NewRequest("GET", upstream.URL+path, nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, get("/x", nil), 200)
	assert.Equal(t, get("/x", map[string]string{"X-Answers": "yes"}), http.StatusForbidden)
	assert.Equal(t, audit.last(t).Rule, uhost+"/**")

	assert.Equal(t, get("/broken/x", nil), http.StatusForbidden)
	ev := audit.last(t)
	assert.Equal(t, ev.Reason, "when-error")
	assert.ContainsString(t, ev.WhenError, uhost+"/broken/**: ")
}

func TestWhenMustCallMatch(t *testing.T) {
	r := whenRule(t, []RawEntry{{Match: "github.com/**", When: `x = req.path`}}, nil)
	v := ask(r, "/x", "", nil)
	assert.That(t, !v.Allowed, "%+v", v)
	assert.ContainsString(t, v.WhenError, "did not call out.match")
	r = whenRule(t, []RawEntry{{Match: "github.com/**", When: "out.match(True)\nout.match(True)"}}, nil)
	assert.ContainsString(t, ask(r, "/x", "", nil).WhenError, "called twice")
}

// the refusal a sole allow gives says its when failed, and a reading its url
// part does not take ends the walk before its when is asked.
func TestWhenAllowRefusal(t *testing.T) {
	r := whenRule(t, []RawEntry{{Match: "github.com/**", When: `out.match(1)`}}, nil)
	v := ask(r, "/x", "", nil)
	assert.That(t, !v.Allowed && v.Reason == "when-error", "%+v", v)

	r = whenRule(t, []RawEntry{{Match: "github.com/public/**", When: `out.match(1)`}}, nil)
	v = ask(r, "/public/x", "", nil)
	assert.That(t, v.Reason == "when-error", "the first reading is asked: %+v", v)
	v = ask(r, "/elsewhere", "", nil)
	assert.That(t, v.Reason == "url-not-allowed" && v.WhenError == "", "%+v", v)
}

func TestCutWhenError(t *testing.T) {
	assert.Equal(t, len(CutWhenError(strings.Repeat("x", 500))), whenErrMax)
	assert.Equal(t, CutWhenError("short"), "short")
}
