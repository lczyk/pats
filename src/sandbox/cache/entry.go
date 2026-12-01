// Package cache is the run's caching forward proxy (docs/spec/cache-proxy.md):
// one for each place a run uses, shared by the sandboxes there, which keeps
// the answers its entries name and serves them to the next pair that asks.
// it is an upstream to the egress proxy and to an open sandbox, and knows
// neither: it sees clients.
package cache

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lczyk/pats/src/sandbox/proxy"
	"github.com/lczyk/pats/src/starlib"
)

// RawEntry is one entry of a `cache:` list as a config writes it: a line, or
// a mapping of match and any of except, when, key and store. a line that is
// a kind's name, or a mapping of kind and hosts, names a cache kind
// (docs/spec/cache-kinds.md), which pats resolves into Spec before the cache
// reads it.
type RawEntry struct {
	Match     string
	Except    []string
	When      string
	Key       string
	Store     string
	Kind      string
	KindHosts []string
	Spec      *KindSpec
}

type rawMapping struct {
	Match     string    `yaml:"match,omitempty" json:"match,omitempty"`
	Except    []string  `yaml:"except,omitempty" json:"except,omitempty"`
	When      string    `yaml:"when,omitempty" json:"when,omitempty"`
	Key       string    `yaml:"key,omitempty" json:"key,omitempty"`
	Store     string    `yaml:"store,omitempty" json:"store,omitempty"`
	Kind      string    `yaml:"kind,omitempty" json:"kind,omitempty"`
	KindHosts []string  `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	Spec      *KindSpec `yaml:"-" json:"spec,omitempty"`
}

func (r RawEntry) plain() bool {
	return len(r.Except) == 0 && r.When == "" && r.Key == "" && r.Store == "" && len(r.KindHosts) == 0 && r.Spec == nil
}

// lineIsKind says a line names a kind, not a host: no dot, slash or colon.
func lineIsKind(s string) bool { return !strings.ContainsAny(s, "./:") }

func (r RawEntry) MarshalYAML() (any, error) {
	if r.plain() && r.Kind != "" {
		return r.Kind, nil
	}
	if r.plain() {
		return r.Match, nil
	}
	return rawMapping(r), nil
}

func (r RawEntry) MarshalJSON() ([]byte, error) {
	if r.plain() && r.Kind != "" {
		return json.Marshal(r.Kind)
	}
	if r.plain() {
		return json.Marshal(r.Match)
	}
	return json.Marshal(rawMapping(r))
}

// Same reports whether two entries are written alike.
func (r RawEntry) Same(o RawEntry) bool {
	if r.Match != o.Match || r.When != o.When || r.Key != o.Key || r.Store != o.Store || r.Kind != o.Kind ||
		strings.Join(r.KindHosts, "\x00") != strings.Join(o.KindHosts, "\x00") || len(r.Except) != len(o.Except) {
		return false
	}
	for i := range r.Except {
		if r.Except[i] != o.Except[i] {
			return false
		}
	}
	return true
}

func (r *RawEntry) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if node.Tag == "!!null" || strings.TrimSpace(node.Value) == "" {
			return fmt.Errorf("line %d: an entry is a host, or a host and a path", node.Line)
		}
		if lineIsKind(node.Value) {
			if !KindName(node.Value) {
				return fmt.Errorf("line %d: %q is no kind's name, nor a host (a host with no dot is written `match: %s`)", node.Line, node.Value, node.Value)
			}
			*r = RawEntry{Kind: node.Value}
			return nil
		}
		*r = RawEntry{Match: node.Value}
		return nil
	case yaml.MappingNode:
		var m RawEntry
		seen := map[string]bool{}
		for i := 0; i+1 < len(node.Content); i += 2 {
			k, v := node.Content[i], node.Content[i+1]
			if seen[k.Value] {
				return fmt.Errorf("line %d: %s is written twice in one entry", k.Line, k.Value)
			}
			seen[k.Value] = true
			str := func() (string, error) {
				if v.Kind != yaml.ScalarNode || v.Tag == "!!null" || strings.TrimSpace(v.Value) == "" {
					return "", fmt.Errorf("line %d: %s: want text", v.Line, k.Value)
				}
				return v.Value, nil
			}
			var err error
			switch k.Value {
			case "match":
				m.Match, err = str()
			case "when":
				m.When, err = str()
			case "key":
				m.Key, err = str()
			case "store":
				m.Store, err = str()
			case "kind":
				m.Kind, err = str()
			case "hosts":
				if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
					return fmt.Errorf("line %d: hosts: want a list of one or more hosts", v.Line)
				}
				for _, item := range v.Content {
					if item.Kind != yaml.ScalarNode || item.Value == "" {
						return fmt.Errorf("line %d: hosts: an item is a host", item.Line)
					}
					m.KindHosts = append(m.KindHosts, item.Value)
				}
			case "except":
				if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
					return fmt.Errorf("line %d: except: want a list of one or more url parts", v.Line)
				}
				for _, item := range v.Content {
					if item.Kind != yaml.ScalarNode || item.Value == "" {
						return fmt.Errorf("line %d: except: an item is a url part", item.Line)
					}
					m.Except = append(m.Except, item.Value)
				}
			default:
				return fmt.Errorf("line %d: unknown field %q in a cache entry (it takes match, except, when, key and store, or kind and hosts)", k.Line, k.Value)
			}
			if err != nil {
				return err
			}
		}
		switch {
		case m.Kind != "" && m.Match != "":
			return fmt.Errorf("line %d: an entry is a kind or a match, not both", node.Line)
		case m.Kind != "" && (len(m.Except) > 0 || m.When != "" || m.Key != "" || m.Store != ""):
			return fmt.Errorf("line %d: a kind entry takes hosts and nothing else: its scripts are the kind's", node.Line)
		case m.Kind != "" && !KindName(m.Kind):
			return fmt.Errorf("line %d: %q is no kind's name", node.Line, m.Kind)
		case m.Kind != "":
		case len(m.KindHosts) > 0:
			return fmt.Errorf("line %d: hosts goes with a kind", node.Line)
		case m.Match == "":
			return fmt.Errorf("line %d: a cache entry written as a mapping needs a match", node.Line)
		case m.plain():
			return fmt.Errorf("line %d: a mapping with a match alone: write it as a line", node.Line)
		}
		*r = m
		return nil
	}
	return fmt.Errorf("line %d: a cache entry is a line, or a mapping of match, except, when, key and store", node.Line)
}

func (r *RawEntry) UnmarshalJSON(data []byte) error {
	var line string
	if err := json.Unmarshal(data, &line); err == nil {
		if line == "" {
			return errors.New("an empty cache entry")
		}
		if lineIsKind(line) {
			*r = RawEntry{Kind: line}
			return nil
		}
		*r = RawEntry{Match: line}
		return nil
	}
	var m rawMapping
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return fmt.Errorf("a cache entry: %w", err)
	}
	if m.Match == "" && m.Kind == "" {
		return errors.New("a cache entry written as a mapping needs a match")
	}
	*r = RawEntry(m)
	return nil
}

// Entry is a parsed cache entry: a host entry, or a kind.
type Entry struct {
	Raw   RawEntry
	e     proxy.Entry
	key   *starlib.Script
	store *starlib.Script
	kind  *Kind
}

// Parse checks a cache entry. it is read as an egress allow is, which for a
// cache is the closed way: an entry covers a request only when every reading
// of its path matches. what this step of the cache leaves out is refused by
// name.
func (r RawEntry) Parse() (Entry, error) {
	if r.Kind != "" {
		if r.Spec == nil {
			return Entry{}, fmt.Errorf("kind %q: not resolved", r.Kind)
		}
		spec := *r.Spec
		if len(r.KindHosts) > 0 {
			spec.Hosts = r.KindHosts
		}
		k, err := spec.Compile()
		if err != nil {
			return Entry{}, fmt.Errorf("kind %q: %w", r.Kind, err)
		}
		return Entry{Raw: r, kind: k}, nil
	}
	e, err := proxy.ParseRawEntry(proxy.RawEntry{Match: r.Match, Except: r.Except, When: r.When}, false)
	if err != nil {
		return Entry{}, err
	}
	if e.Methods() != nil {
		return Entry{}, errors.New("a method has no place in a cache entry: a cache keeps answers to GET")
	}
	out := Entry{Raw: r, e: e}
	if r.Key != "" {
		if out.key, err = starlib.CompileScript("key", r.Key, "req", "re", "out"); err != nil {
			return Entry{}, fmt.Errorf("key: %w", err)
		}
	}
	if r.Store != "" {
		if out.store, err = starlib.CompileScript("store", r.Store, "req", "resp", "re", "out"); err != nil {
			return Entry{}, fmt.Errorf("store: %w", err)
		}
	}
	return out, nil
}

// ParseList parses a whole list.
func ParseList(raws []RawEntry) ([]Entry, error) {
	out := make([]Entry, 0, len(raws))
	for _, r := range raws {
		e, err := r.Parse()
		if err != nil {
			n := r.Match
			if r.Kind != "" {
				n = r.Kind
			}
			return nil, fmt.Errorf("cache %q: %w", n, err)
		}
		out = append(out, e)
	}
	return out, nil
}

// URL says whether the entry names a path, and so terminates its host.
func (e Entry) URL() bool {
	if e.kind != nil {
		return e.kind.url()
	}
	return e.e.URL()
}

// Host is the entry's host part as written.
func (e Entry) Host() string { return e.e.Raw }
