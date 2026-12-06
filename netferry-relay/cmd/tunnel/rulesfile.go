package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hoveychen/netferry/relay/internal/stats"
	"github.com/hoveychen/netferry/relay/internal/store"
)

// rulesDoc is rules.json as the `rules` subcommand edits it. Only the
// per-host overrides (`rules`) are decoded; every other top-level field —
// ruleGroups, finalRoute, knownHosts and anything a newer desktop adds — is
// kept as raw JSON and written back untouched.
type rulesDoc struct {
	rules map[string]store.RouteMode
	raw   map[string]json.RawMessage
}

// rulesDocKeyOrder is the field order serde writes for the desktop's RuleSet
// (netferry-desktop/src-tauri/src/rules.rs); unknown fields follow, sorted.
var rulesDocKeyOrder = []string{"rules", "ruleGroups", "finalRoute", "knownHosts"}

// rulesDocDefaults fill fields missing from the file, matching serde's
// #[serde(default)] values for RuleSet.
var rulesDocDefaults = map[string]json.RawMessage{
	"ruleGroups": json.RawMessage(`[]`),
	"finalRoute": json.RawMessage(`{"kind":"tunnel"}`),
	"knownHosts": json.RawMessage(`[]`),
}

func parseRulesDoc(data []byte) (*rulesDoc, error) {
	d := &rulesDoc{rules: map[string]store.RouteMode{}, raw: map[string]json.RawMessage{}}
	if len(bytes.TrimSpace(data)) == 0 {
		return d, nil
	}
	if err := json.Unmarshal(data, &d.raw); err != nil {
		return nil, fmt.Errorf("parse rules.json: %w", err)
	}
	if r, ok := d.raw["rules"]; ok && string(bytes.TrimSpace(r)) != "null" {
		if err := json.Unmarshal(r, &d.rules); err != nil {
			return nil, fmt.Errorf("parse rules.json rules: %w", err)
		}
	}
	delete(d.raw, "rules")
	return d, nil
}

func loadRulesDoc(path string) (*rulesDoc, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseRulesDoc(data)
}

// field returns a top-level field, or its serde default when absent.
func (d *rulesDoc) field(key string) json.RawMessage {
	if v, ok := d.raw[key]; ok && string(bytes.TrimSpace(v)) != "null" {
		return v
	}
	return rulesDocDefaults[key]
}

// marshal renders the document exactly as serde_json::to_string_pretty
// renders the desktop's RuleSet: two-space indent, `"k": v`, keys in struct
// order, BTreeMap (sorted) rule keys, no trailing newline.
func (d *rulesDoc) marshal() ([]byte, error) {
	var buf bytes.Buffer
	enc := func(v any) ([]byte, error) {
		var b bytes.Buffer
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		if err := e.Encode(v); err != nil {
			return nil, err
		}
		return bytes.TrimRight(b.Bytes(), "\n"), nil
	}
	buf.WriteByte('{')
	first := true
	write := func(key string, val []byte) error {
		if !first {
			buf.WriteByte(',')
		}
		first = false
		k, err := enc(key)
		if err != nil {
			return err
		}
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(val)
		return nil
	}
	rules := make(map[string]store.RouteMode, len(d.rules))
	for k, v := range d.rules {
		rules[k] = store.RouteMode{Kind: store.NormalizeRouteKind(v.Kind)}
	}
	rb, err := enc(rules) // encoding/json sorts map keys, like BTreeMap
	if err != nil {
		return nil, err
	}
	if err := write("rules", rb); err != nil {
		return nil, err
	}
	for _, k := range rulesDocKeyOrder[1:] {
		if err := write(k, d.field(k)); err != nil {
			return nil, err
		}
	}
	var extra []string
	for k := range d.raw {
		if !contains(rulesDocKeyOrder, k) {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		if err := write(k, d.raw[k]); err != nil {
			return nil, err
		}
	}
	buf.WriteByte('}')
	var out bytes.Buffer
	if err := json.Indent(&out, buf.Bytes(), "", "  "); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// save writes the document atomically: a temp file in the same directory,
// fsync, then rename over the target, so the desktop never reads a torn file.
func (d *rulesDoc) save(path string) error {
	data, err := d.marshal()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".rules.json.tmp.*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// Keep the original file's permissions.
		if st, serr := os.Stat(path); serr == nil {
			os.Chmod(name, st.Mode().Perm())
		}
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// routeTable is the body the desktop POSTs to /routes for this rule set
// (sidecar.rs routes_body): overrides, groups (id/name ignored), final.
func (d *rulesDoc) routeTable() (stats.RouteTable, error) {
	t := stats.RouteTable{Overrides: map[string]stats.RouteMode{}}
	for k, v := range d.rules {
		t.Overrides[k] = stats.RouteMode{Kind: stats.RouteKind(v.Kind)}
	}
	if err := json.Unmarshal(d.field("ruleGroups"), &t.Groups); err != nil {
		return t, fmt.Errorf("parse rules.json ruleGroups: %w", err)
	}
	if err := json.Unmarshal(d.field("finalRoute"), &t.Final); err != nil {
		return t, fmt.Errorf("parse rules.json finalRoute: %w", err)
	}
	return stats.NormalizeRouteTable(t), nil
}

// normalizeRuleTarget validates a per-host rule key and returns it in the
// form the tunnel matches against: a lowercased host, a `*.suffix` wildcard,
// an IPv4 address, or an IPv6 address in brackets (the tunnel keys IPv6
// destinations as "[addr]").
func normalizeRuleTarget(in string) (string, error) {
	s := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(in)), ".")
	if s == "" {
		return "", errors.New("empty target")
	}
	if strings.Contains(s, "/") {
		return "", fmt.Errorf("%q: CIDR ranges are not supported; give a single IP, host or *.suffix", in)
	}
	if ip := net.ParseIP(strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")); ip != nil {
		if ip.To4() != nil {
			return ip.To4().String(), nil
		}
		return "[" + ip.String() + "]", nil
	}
	wild := strings.HasPrefix(s, "*.")
	host := strings.TrimPrefix(s, "*.")
	// "=" makes NormalizeDomain check the label syntax without requiring a
	// registrable domain, so "*.cn" and intranet names are allowed.
	n, ok := store.NormalizeDomain("=" + host)
	if !ok || strings.Contains(host, "*") {
		return "", fmt.Errorf("%q is not a valid host, IP or *.suffix", in)
	}
	n = strings.TrimPrefix(n, "=")
	if wild {
		return "*." + n, nil
	}
	return n, nil
}

func parseRouteKind(s string) (string, error) {
	switch k := strings.ToLower(strings.TrimSpace(s)); k {
	case store.RouteTunnel, store.RouteDirect, store.RouteBlocked:
		return k, nil
	}
	return "", fmt.Errorf("route must be direct, tunnel or blocked (got %q)", s)
}
