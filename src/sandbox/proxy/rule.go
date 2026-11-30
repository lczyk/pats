package proxy

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	pathpkg "path"
	"regexp"
	"regexp/syntax"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"github.com/lczyk/pats/src/starlib"
)

// Entry is one parsed allow or deny line:
//
//	[METHODS ]<host-entry>[/<glob> | ~<regexp>]
//
// the host entry is a literal host, a suffix (".x" or "*.x"), or an ip, each
// with an optional port. a glob or a regexp makes it a url entry, which also
// marks its host for tls termination. METHODS is a comma list of upper-case
// http methods, allowed only on a url entry (a tunnel cannot see a method).
type Entry struct {
	Raw     string
	host    string     // normalised; "" for an ip entry
	suffix  bool       // host matches itself and any subdomain
	ip      netip.Addr // valid for an ip entry
	port    uint16     // 0: 80 or 443
	methods []string   // nil: any
	urlRe   *regexp.Regexp
	queryRe *regexp.Regexp // an allow's urlRe over path?query: see spelledQuery
	urlText string         // the glob or the regexp as written
	urlIsRe bool
	deny    bool
	// except are the requests the entry leaves alone (except.go). each is a
	// url part of its own, with no host, read as the other list reads one.
	except []Entry
	// when narrows the entry by what else the request holds (when.go). nil:
	// the url part decides alone.
	when *starlib.Script
}

// URL reports whether the entry filters on the path (and so mitm's its host).
func (e Entry) URL() bool { return e.urlRe != nil }

// Methods reports the entry's method prefix, nil for none.
func (e Entry) Methods() []string { return e.methods }

var methodsRe = regexp.MustCompile(`^[A-Z]+(,[A-Z]+)*$`)

// ParseEntry parses one allow or deny line. deny selects the case rule for the
// url part: a deny matches the path case-insensitively, an allow exactly.
func ParseEntry(raw string, deny bool) (Entry, error) {
	e := Entry{Raw: strings.TrimSpace(raw), deny: deny}
	s := e.Raw
	if s == "" {
		return e, errors.New("empty entry")
	}
	if first, rest, ok := strings.Cut(s, " "); ok && methodsRe.MatchString(first) {
		e.methods = strings.Split(first, ",")
		s = strings.TrimSpace(rest)
	}
	var hostPart, glob, re string
	if h, r, ok := strings.Cut(s, " ~"); ok {
		hostPart, re = strings.TrimSpace(h), r
		if re == "" {
			return e, errors.New("empty regexp after ~")
		}
	} else if h, g, ok := strings.Cut(s, "/"); ok {
		hostPart, glob = h, "/"+g
	} else {
		hostPart = s
	}
	if strings.ContainsAny(hostPart, " \t") {
		return e, fmt.Errorf("unexpected whitespace in %q", hostPart)
	}
	if err := e.parseHost(hostPart); err != nil {
		return e, err
	}
	switch {
	case re != "":
		if deny {
			re = "(?i)" + re
		}
		compiled, err := regexp.Compile(re)
		if err != nil {
			return e, fmt.Errorf("regexp: %w", err)
		}
		e.urlRe, e.urlText, e.urlIsRe = compiled, re, true
	case glob != "":
		compiled, err := globRe(glob, deny)
		if err != nil {
			return e, fmt.Errorf("glob: %w", err)
		}
		e.urlRe, e.urlText = compiled, glob
	}
	if e.urlRe != nil && !deny {
		var err error
		if e.queryRe, err = spelledQuery(e.urlRe); err != nil {
			return e, fmt.Errorf("regexp: %w", err)
		}
	}
	if e.methods != nil && e.urlRe == nil {
		return e, fmt.Errorf("a method needs a url entry: write %s %s/**", strings.Join(e.methods, ","), hostPart)
	}
	return e, nil
}

// parseHost fills host/suffix/ip/port from "[*.|.]host[:port]", "ip[:port]"
// or "[ipv6]:port".
func (e *Entry) parseHost(s string) error {
	if s == "" {
		return errors.New("missing host")
	}
	if ip, err := netip.ParseAddr(s); err == nil { // bare ip, v6 included
		e.ip = ip.Unmap().WithZone("")
		return nil
	}
	host, port := s, ""
	if strings.Contains(s, ":") {
		h, p, err := splitHostPortStrict(s)
		if err != nil {
			return err
		}
		host, port = h, p
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return fmt.Errorf("bad port %q", port)
		}
		e.port = uint16(n)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		e.ip = ip.Unmap().WithZone("")
		return nil
	}
	if strings.HasPrefix(host, "*.") {
		host, e.suffix = host[1:], true
	}
	if strings.HasPrefix(host, ".") {
		host, e.suffix = host[1:], true
	}
	if host == "" || strings.Contains(host, "*") {
		return fmt.Errorf("host %q must be a literal hostname or a .suffix", s)
	}

	n, err := NormalizeHost(host)
	if err != nil {
		return fmt.Errorf("host %q: %w", host, err)
	}
	if ip, err := netip.ParseAddr(n); err == nil {
		// an address written with the root's dot.
		if e.suffix {
			return fmt.Errorf("host %q: an address has no subdomains", s)
		}
		e.ip = ip
		return nil
	}
	e.host = n
	return nil
}

// splitHostPortStrict is net.SplitHostPort for "host:port" and "[v6]:port",
// rejecting a bare v6 literal (the caller tried that form first).
func splitHostPortStrict(s string) (host, port string, err error) {
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end < 0 || end+1 >= len(s) || s[end+1] != ':' {
			return "", "", fmt.Errorf("bad host:port %q", s)
		}
		return s[1:end], s[end+2:], nil
	}
	if strings.Count(s, ":") != 1 {
		return "", "", fmt.Errorf("bad host:port %q", s)
	}
	host, port, _ = strings.Cut(s, ":")
	return host, port, nil
}

// globRe compiles a path glob to a full match over the path, with the query
// appended when the glob names one. "*" matches within one path segment, "/"
// excluded, and "**" matches anything, "/" included, as gitignore reads them:
// "github.com/*/repo**" pins the owner segment and takes all under the repo.
func globRe(glob string, deny bool) (*regexp.Regexp, error) {
	var b strings.Builder
	if deny {
		b.WriteString("(?i)")
	}
	b.WriteString("^")
	for i := 0; i < len(glob); {
		switch {
		case strings.HasPrefix(glob[i:], "**"):
			b.WriteString(".*")
			for i < len(glob) && glob[i] == '*' {
				i++
			}
		case glob[i] == '*':
			b.WriteString("[^/]*")
			i++
		default:
			j := strings.IndexByte(glob[i:], '*')
			if j < 0 {
				j = len(glob) - i
			}
			b.WriteString(regexp.QuoteMeta(glob[i : i+j]))
			i += j
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

// NormalizeHost canonicalises a hostname for matching: idna to ascii (which
// maps case as a resolver does), the root's trailing dot stripped. an ip
// literal comes back as its canonical text. there is one form per name, so
// what comes out normalises to itself, and what is no name is refused, never
// turned into one: an empty label ("a..b", ".a", "a.."), a label or a name
// too long for dns, and a name ending in a number that is no address
// ("127.1", "0x7f000001"), which some resolvers read as one.
func NormalizeHost(h string) (string, error) {
	h = strings.TrimSpace(h)
	if ip, err := netip.ParseAddr(strings.Trim(strings.TrimSuffix(h, "."), "[]")); err == nil {
		// without its zone, which names an interface of the client's.
		return ip.Unmap().WithZone("").String(), nil
	}
	// idna first: it is what turns a full-width dot into a dot, and what
	// lowers a letter the way the name is looked up (strings.ToLower lowers
	// a dotted capital I to another name).
	a, err := idna.Lookup.ToASCII(h)
	if err != nil {
		return "", err
	}
	a = strings.ToLower(strings.TrimSuffix(a, "."))
	if a == "" {
		return "", errors.New("empty host")
	}
	if len(a) > 253 {
		return "", fmt.Errorf("host %q is longer than a name can be", h)
	}
	labels := strings.Split(a, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return "", fmt.Errorf("host %q has an empty or an overlong label", h)
		}
	}
	if last := labels[len(labels)-1]; numeric(last) {
		return "", fmt.Errorf("host %q ends in a number and is no address", h)
	}
	return a, nil
}

// numeric says whether a label reads as a number to inet_aton: digits, or
// hex behind 0x.
func numeric(label string) bool {
	digits := "0123456789"
	if rest, ok := strings.CutPrefix(label, "0x"); ok {
		label, digits = rest, "0123456789abcdef"
	}
	return strings.Trim(label, digits) == ""
}

// matchesHost reports whether the entry covers host (normalised) on port.
func (e Entry) matchesHost(host string, port uint16) bool {
	if e.port != 0 {
		if port != e.port {
			return false
		}
	} else if port != 80 && port != 443 {
		return false
	}
	if e.ip.IsValid() {
		// a zone names an interface of the client's, not a destination.
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Unmap().WithZone("") == e.ip
	}
	if host == e.host {
		return true
	}
	return e.suffix && strings.HasSuffix(host, "."+e.host)
}

func (e Entry) matchesMethod(method string) bool {
	if e.methods == nil {
		return true
	}
	for _, m := range e.methods {
		if strings.EqualFold(m, method) { // an origin may take "put" for PUT
			return true
		}
	}
	return false
}

// matchesURL is a deny's reading of a request: the entry takes it when it
// takes any reading of the path, so "a/../b" cannot dodge an entry anchored
// on "/b".
func (e Entry) matchesURL(urlPath, rawQuery string) bool {
	for _, p := range denyReadings(urlPath) {
		if e.takesPath(p, rawQuery) {
			return true
		}
	}
	return false
}

// takesPath is a deny's question of one reading of a path: does the url
// part match it, alone or with the query behind it.
func (e Entry) takesPath(p, rawQuery string) bool {
	return e.urlRe.MatchString(p) || (rawQuery != "" && e.urlRe.MatchString(p+"?"+rawQuery))
}

// denyReadings are the paths a deny is tried against: every reading of
// urlPath, and the path as path.Clean leaves it, without the trailing slash
// a reading keeps.
func denyReadings(urlPath string) []string {
	paths := []string{urlPath}
	add := func(p string) {
		if (p == "." && urlPath == "") || slices.Contains(paths, p) {
			return // path.Clean("") is ".", which no request asked for
		}
		paths = append(paths, p)
	}
	add(pathpkg.Clean(urlPath))
	for _, r := range readings(urlPath) {
		add(r.path)
	}
	return paths
}

// reading is one path an origin may serve for a request's.
type reading struct {
	path    string
	rewrote []rewrite // what was read another way to get it, none for the path as sent
	dots    bool      // reading it that way uncovered a dot segment
}

// rewrite is one way an origin may read a path other than as sent.
type rewrite struct {
	apply func(string) string
	// spelt says whether an entry's url part itself writes what the
	// rewrite reads away: such an entry means the path as sent.
	spelt func(e Entry) bool
}

var rewrites = []rewrite{
	// a servlet container drops a segment's ;parameters before it resolves
	// the path: "/public/..;/private" is "/private" to it.
	{dropParams, func(e Entry) bool { return strings.Contains(e.urlText, ";") }},
	// some servers take a backslash for a slash.
	{func(p string) string { return strings.ReplaceAll(p, `\`, "/") }, func(e Entry) bool {
		if e.urlIsRe {
			return strings.Contains(e.urlText, `\\`)
		}
		return strings.Contains(e.urlText, `\`)
	}},
	// some fold a slash or a dot written another way to the ascii one.
	{lookalikes.Replace, func(e Entry) bool { return lookalikes.Replace(e.urlText) != e.urlText }},
	// and some decode a path twice: "%2e%2e" still there is "..".
	{func(p string) string {
		if u, err := url.PathUnescape(p); err == nil {
			return u
		}
		return p
	}, func(e Entry) bool { return strings.Contains(e.urlText, "%") }},
}

var lookalikes = strings.NewReplacer(
	"\uff0f", "/", "\u2215", "/", "\u2044", "/", "\uff3c", "/",
	"\uff0e", ".", "\u2024", ".", "\u3002", ".", "\ufe52", ".", "\uff61", ".")

// readings are the paths an origin may serve for urlPath: the path as sent,
// the path resolved (resolvePath), and both again for each rewrite an origin
// may apply, alone and all together.
func readings(urlPath string) []reading {
	out := []reading{{path: urlPath}}
	if urlPath == "" {
		return out
	}
	add := func(p string, by []rewrite) {
		if !slices.ContainsFunc(out, func(r reading) bool { return r.path == p }) {
			out = append(out, reading{path: p, rewrote: by, dots: by != nil && hasDotSegment(p)})
		}
	}
	add(resolvePath(urlPath), nil)
	all, applied := urlPath, []rewrite(nil)
	for _, rw := range rewrites {
		if as := rw.apply(urlPath); as != urlPath {
			add(as, []rewrite{rw})
			if r := resolvePath(as); r != as {
				out = append(out, reading{path: r, rewrote: []rewrite{rw}, dots: hasDotSegment(as)})
			}
		}
		if as := rw.apply(all); as != all {
			all, applied = as, append(applied, rw)
		}
	}
	if len(applied) > 1 {
		add(all, applied)
		if r := resolvePath(all); r != all {
			out = append(out, reading{path: r, rewrote: applied, dots: hasDotSegment(all)})
		}
	}
	return out
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// dropParams is urlPath with each segment cut at its first ";".
func dropParams(urlPath string) string {
	if !strings.Contains(urlPath, ";") {
		return urlPath
	}
	segs := strings.Split(urlPath, "/")
	for i, seg := range segs {
		segs[i], _, _ = strings.Cut(seg, ";")
	}
	return strings.Join(segs, "/")
}

// resolvePath is the path an origin serves for urlPath: dot segments and
// doubled slashes gone, as path.Clean leaves it, with the trailing slash a
// directory keeps ("/a/b/.." is "/a/").
func resolvePath(urlPath string) string {
	if urlPath == "" {
		return ""
	}
	r := pathpkg.Clean(urlPath)
	for _, dir := range []string{"/", "/.", "/.."} {
		if strings.HasSuffix(urlPath, dir) && r != "/" {
			return r + "/"
		}
	}
	return r
}

// admitsURL is an allow's reading of a request, which errs the other way to
// matchesURL: the entry admits a path only when every reading of it matches,
// so "/public/../private" does not pass for "/public/**". an entry that
// itself writes what a rewrite reads away ("/wiki/a;b") means the path as
// sent, and is held to that rewrite only where it uncovers a dot segment.
func (e Entry) admitsURL(urlPath, rawQuery string) bool {
	for _, r := range readings(urlPath) {
		if e.admitsPath(r.path, rawQuery) {
			continue
		}
		if r.rewrote == nil || r.dots || slices.ContainsFunc(r.rewrote, func(rw rewrite) bool { return !rw.spelt(e) }) {
			return false
		}
	}
	return true
}

// querySep stands for the "?" between a path and its query in what queryRe
// is matched against: a rune of its own, so that "?" can be told from one
// inside the query. a request that holds the rune itself matches nothing.
const querySep = '\uE000'

// admitsPath matches one reading of a path: alone, or with the query behind
// it when the entry spells the "?" between them. the match must begin in the
// path or at that "?": one inside the query would let a query stand in for
// the path the entry asks for.
func (e Entry) admitsPath(p, rawQuery string) bool {
	if e.urlRe.MatchString(p) {
		return true
	}
	if rawQuery == "" || strings.ContainsRune(p, querySep) || strings.ContainsRune(rawQuery, querySep) {
		return false
	}
	loc := e.queryRe.FindStringIndex(p + string(querySep) + rawQuery)
	return loc != nil && loc[0] <= len(p)
}

// spelledQuery is re for matching a path and its query joined by querySep:
// a "?" the entry spells matches the join as well as a "?", and no wildcard
// does. so the query is reached only through a spelled "?", and a "*" or a
// "[^/]+" written for a path segment cannot take the join and what follows
// it ("/repos/?/x" for "/repos/*/x"), while past it a "?" is a character
// like any other.
func spelledQuery(re *regexp.Regexp) (*regexp.Regexp, error) {
	tree, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return nil, err
	}
	return regexp.Compile(spellQuery(tree).String())
}

func spellQuery(re *syntax.Regexp) *syntax.Regexp {
	spelled := func() *syntax.Regexp {
		return &syntax.Regexp{Op: syntax.OpCharClass, Rune: []rune{'?', '?', querySep, querySep}}
	}
	switch re.Op {
	case syntax.OpAnyChar:
		re.Op, re.Rune = syntax.OpCharClass, []rune{0, querySep - 1, querySep + 1, unicode.MaxRune}
	case syntax.OpAnyCharNotNL:
		re.Op, re.Rune = syntax.OpCharClass, []rune{0, '\n' - 1, '\n' + 1, querySep - 1, querySep + 1, unicode.MaxRune}
	case syntax.OpCharClass:
		// a class that lists "?" by itself spells it; a range is a wildcard.
		var out []rune
		for i := 0; i+1 < len(re.Rune); i += 2 {
			lo, hi := re.Rune[i], re.Rune[i+1]
			switch {
			case lo == '?' && hi == '?':
				out = append(out, lo, hi, querySep, querySep)
			case querySep < lo || hi < querySep:
				out = append(out, lo, hi)
			default:
				if lo < querySep {
					out = append(out, lo, querySep-1)
				}
				if querySep < hi {
					out = append(out, querySep+1, hi)
				}
			}
		}
		// the join is listed after the "?" it stands for: back in order.
		pairs := make([][2]rune, 0, len(out)/2)
		for i := 0; i+1 < len(out); i += 2 {
			pairs = append(pairs, [2]rune{out[i], out[i+1]})
		}
		sort.Slice(pairs, func(i, j int) bool { return pairs[i][0] < pairs[j][0] })
		out = out[:0]
		for _, pr := range pairs {
			out = append(out, pr[0], pr[1])
		}
		if re.Rune = out; len(out) == 0 {
			re.Op = syntax.OpNoMatch
		}
	case syntax.OpLiteral:
		if !slices.Contains(re.Rune, '?') && !slices.Contains(re.Rune, querySep) {
			break
		}
		var parts []*syntax.Regexp
		start := 0
		for i, r := range re.Rune {
			if r != '?' && r != querySep {
				continue
			}
			if i > start {
				parts = append(parts, &syntax.Regexp{Op: syntax.OpLiteral, Flags: re.Flags, Rune: slices.Clone(re.Rune[start:i])})
			}
			if r == '?' {
				parts = append(parts, spelled())
			} else {
				// the rune itself, written into an entry, is not the join.
				parts = append(parts, &syntax.Regexp{Op: syntax.OpNoMatch})
			}
			start = i + 1
		}
		if start < len(re.Rune) {
			parts = append(parts, &syntax.Regexp{Op: syntax.OpLiteral, Flags: re.Flags, Rune: slices.Clone(re.Rune[start:])})
		}
		if len(parts) == 1 {
			return parts[0]
		}
		return &syntax.Regexp{Op: syntax.OpConcat, Sub: parts}
	}
	for i, sub := range re.Sub {
		re.Sub[i] = spellQuery(sub)
	}
	return re
}

// Rule is one egress policy: a default verdict and the parsed exceptions.
type Rule struct {
	DefaultAllow bool
	Allow        []Entry
	Deny         []Entry
	// Methods is the methods posture: nil passes every method, else a request
	// whose method is not in it is refused unless an allow entry's own method
	// prefix admits it. a posture makes every allowed host but the exempt ones
	// inspected, since a tunnel cannot show a method.
	Methods map[string]bool
	// Exempt are hosts the posture does not make inspected: the harness's own
	// (its inference api, token refresh). a request seen on one anyway (an
	// explicit url entry, plain http) is held to the posture.
	Exempt []Entry
}

// ParseRule parses allow and deny lines into a Rule, naming the first bad one.
func ParseRule(defaultAllow bool, allow, deny []string) (Rule, error) {
	return ParseRawRule(defaultAllow, Lines(allow...), Lines(deny...))
}

// ParseRawRule is ParseRule for entries as a policy writes them, exceptions
// and all.
func ParseRawRule(defaultAllow bool, allow, deny []RawEntry) (Rule, error) {
	r := Rule{DefaultAllow: defaultAllow}
	for _, raw := range allow {
		e, err := ParseRawEntry(raw, false)
		if err != nil {
			return r, fmt.Errorf("allow %q: %w", raw.Match, err)
		}
		r.Allow = append(r.Allow, e)
	}
	for _, raw := range deny {
		e, err := ParseRawEntry(raw, true)
		if err != nil {
			return r, fmt.Errorf("deny %q: %w", raw.Match, err)
		}
		r.Deny = append(r.Deny, e)
	}
	return r, nil
}

// Verdict is one policy decision with the entry that made it (or "default")
// and, on a refusal, why. WhenError is the first predicate that failed on the
// way to it, whatever the verdict: "<entry>: <message>".
type Verdict struct {
	Allowed   bool
	Rule      string
	Reason    string
	WhenError string
}

// DecideHost is the verdict available before any request is seen: a bare deny
// entry on the host refuses, any allow entry on the host passes (a url entry's
// path check comes later), else the default. unparseable hosts are refused.
func (r Rule) DecideHost(host string, port uint16) Verdict {
	host, err := NormalizeHost(host)
	if err != nil {
		return Verdict{Rule: "default", Reason: "bad-host"}
	}
	for _, e := range r.Deny {
		if !e.URL() && e.matchesHost(host, port) {
			return Verdict{Rule: e.Raw}
		}
	}
	for _, e := range r.Allow {
		if e.matchesHost(host, port) {
			return Verdict{Allowed: true, Rule: e.Raw}
		}
	}
	return r.defaultVerdict()
}

// Decide is the full verdict for a request the proxy can see, with no
// headers: Req for one that has them.
func (r Rule) Decide(host string, port uint16, method, urlPath, rawQuery string) Verdict {
	return r.decide(Req{Host: host, Port: port, Method: method, Path: urlPath, RawQuery: rawQuery}, nil)
}

// DecideReq is the full verdict for a request the proxy can see: deny entries
// first (bare or url, method included), then allow entries, with a host that
// has only url allow entries refused when none matches, then the default. an
// entry leaves alone what its except names: a deny goes on to the next
// entry, an allow counts as one that did not admit. a when narrows its
// entry: a deny takes a request when one reading of the path satisfies both
// its url part and its when, an allow admits one when every reading does.
func (r Rule) DecideReq(q Req) Verdict { return r.decide(q, nil) }

// DecideTrace is DecideReq, and the entries that matched the request and left
// it alone on the way to the verdict, in the order they were asked.
func (r Rule) DecideTrace(q Req) (Verdict, []Left) {
	var left []Left
	return r.decide(q, &left), left
}

func (r Rule) decide(q Req, left *[]Left) Verdict {
	note := func(l Left) {
		if left != nil {
			*left = append(*left, l)
		}
	}
	host, err := NormalizeHost(q.Host)
	if err != nil {
		return Verdict{Rule: "default", Reason: "bad-host"}
	}
	q.Host = host
	port, method, urlPath, rawQuery := q.Port, q.Method, q.Path, q.RawQuery
	ask := newAsked()
	done := func(v Verdict) Verdict {
		v.WhenError = ask.err
		return v
	}
	// a path that is no text (bytes that are no utf-8, a control character)
	// has no reading to match on: an origin that makes something of it is
	// not one to guess at, so a url deny takes it and no url allow admits it.
	odd := !utf8.ValidString(urlPath) || strings.ContainsFunc(urlPath, unicode.IsControl)
	for _, e := range r.Deny {
		if !e.matchesHost(host, port) || !e.matchesMethod(method) {
			continue
		}
		failed := false
		if e.URL() && !odd {
			var takes bool
			takes, failed = e.takesWhen(q, ask)
			if !takes {
				continue
			}
		}
		// a path that is no text is spared by nothing.
		if !odd {
			if x := e.spared(method, urlPath, rawQuery); x != nil {
				note(Left{Deny: true, Entry: e.Raw, Item: x.Raw})
				continue
			}
		}
		v := Verdict{Rule: e.Raw}
		if failed {
			v.Reason = "when-error"
		}
		return done(v)
	}
	// an allow entry that names the request's method overrides the posture,
	// wherever it sits in the list; any other match is subject to it.
	var restricted, matched *Entry
	restrictedFailed := false
	for i, e := range r.Allow {
		if !e.matchesHost(host, port) {
			continue
		}
		if !e.URL() {
			if matched == nil {
				matched = &r.Allow[i]
			}
			continue
		}
		admits, failed := false, false
		if e.matchesMethod(method) && !odd {
			admits, failed = e.admitsWhen(q, ask)
		}
		if admits {
			if x := e.withheld(method, urlPath, rawQuery); x != nil {
				note(Left{Entry: e.Raw, Item: x.Raw})
				admits = false
			}
		}
		switch {
		case admits && e.methods != nil:
			return done(Verdict{Allowed: true, Rule: e.Raw})
		case admits:
			if matched == nil {
				matched = &r.Allow[i]
			}
		case restricted == nil:
			restricted, restrictedFailed = &r.Allow[i], failed
		}
	}
	if matched != nil {
		return done(r.posture(method, Verdict{Allowed: true, Rule: matched.Raw}))
	}
	if restricted != nil {
		reason := "url-not-allowed"
		if restrictedFailed {
			reason = "when-error"
		}
		return done(Verdict{Rule: restricted.Raw, Reason: reason})
	}
	v := r.defaultVerdict()
	if v.Allowed {
		return done(r.posture(method, v))
	}
	return done(v)
}

// takesWhen is a deny's question with its when: the first reading the url
// part takes and the when holds of. a when that fails counts as holding, the
// closed way for a deny, and failed says so. a when is never asked about a
// reading the url part did not take.
func (e Entry) takesWhen(q Req, ask *asked) (takes, failed bool) {
	for _, p := range denyReadings(q.Path) {
		if !e.takesPath(p, q.RawQuery) {
			continue
		}
		if e.when == nil {
			return true, false
		}
		yes, bad := ask.when(e, q, p)
		if bad {
			return true, true
		}
		if yes {
			return true, false
		}
	}
	return false, false
}

// admitsWhen is an allow's question of every reading of the path, in
// order: its url part must match the reading, or be waived for it as
// admitsURL waives, and then its when must hold of it, with no waiver. the
// first reading that fails ends it. a when that fails counts as false, the
// closed way for an allow, and failed says so.
func (e Entry) admitsWhen(q Req, ask *asked) (admits, failed bool) {
	for _, r := range readings(q.Path) {
		if !e.admitsPath(r.path, q.RawQuery) {
			if r.rewrote == nil || r.dots || slices.ContainsFunc(r.rewrote, func(rw rewrite) bool { return !rw.spelt(e) }) {
				return false, false
			}
		}
		if e.when == nil {
			continue
		}
		yes, bad := ask.when(e, q, r.path)
		if bad {
			return false, true
		}
		if !yes {
			return false, false
		}
	}
	return true, false
}

// posture applies the methods posture to an allow verdict: a method it does
// not list is refused, on any host it inspects.
func (r Rule) posture(method string, v Verdict) Verdict {
	if r.Methods == nil || r.Methods[method] {
		return v
	}
	return Verdict{Rule: "methods", Reason: "method"}
}

func (r Rule) exempt(host string, port uint16) bool {
	for _, e := range r.Exempt {
		if e.matchesHost(host, port) {
			return true
		}
	}
	return false
}

func (r Rule) defaultVerdict() Verdict {
	return Verdict{Allowed: r.DefaultAllow, Rule: "default"}
}

// MitmHost reports whether the host's tls must be terminated: some url entry
// names it, or a methods posture is set and the host is not exempt.
func (r Rule) MitmHost(host string, port uint16) bool {
	host, err := NormalizeHost(host)
	if err != nil {
		return false
	}
	for _, list := range [][]Entry{r.Deny, r.Allow} {
		for _, e := range list {
			if e.URL() && e.matchesHost(host, port) {
				return true
			}
		}
	}
	return r.Methods != nil && !r.exempt(host, port)
}

// Covers reports whether the entry's host part covers host on port, as an
// egress list reads it: the host normalised, a suffix taking subdomains, no
// port meaning 80 and 443.
func (e Entry) Covers(host string, port uint16) bool {
	h, err := NormalizeHost(host)
	return err == nil && e.matchesHost(h, port)
}

// Admits reports whether the entry admits a request seen in clear, as an
// allow does: its host, its method, every reading of its path, its when and
// its except. failed is a when that failed, which does not admit.
func (e Entry) Admits(q Req) (admits bool, whenErr string) {
	return e.AdmitsWith(q, NewAsking())
}

// Asking is one request's asking of scripts: the step budget every entry's
// when, and a cache's keys, spend from together, and its decoded parts.
type Asking struct{ a *asked }

// NewAsking starts a request's asking.
func NewAsking() *Asking { return &Asking{a: newAsked()} }

// Budget is the request's step budget, for a script asked beside the whens.
func (k *Asking) Budget() *starlib.Budget { return &k.a.budget }

// AdmitsWith is Admits under a request's asking: a second entry asked about
// the same request spends from the same budget. whenErr is this entry's
// failure only.
func (e Entry) AdmitsWith(q Req, k *Asking) (admits bool, whenErr string) {
	h, err := NormalizeHost(q.Host)
	if err != nil || !e.matchesHost(h, q.Port) || !e.matchesMethod(q.Method) {
		return false, ""
	}
	q.Host = h
	if strings.ContainsFunc(q.Path, unicode.IsControl) || !utf8.ValidString(q.Path) {
		return false, ""
	}
	if !e.URL() {
		return true, ""
	}
	ask := k.a
	before := ask.err
	ok, _ := e.admitsWhen(q, ask)
	if ok && e.withheld(q.Method, q.Path, q.RawQuery) != nil {
		ok = false
	}
	if ask.err != before {
		return ok, ask.err
	}
	return ok, ""
}
