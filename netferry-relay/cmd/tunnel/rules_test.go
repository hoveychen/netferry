package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/hoveychen/netferry/relay/internal/stats"
)

func TestNormalizeRuleTarget(t *testing.T) {
	ok := map[string]string{
		"Example.COM.":       "example.com",
		" *.EastMoney.com ":  "*.eastmoney.com",
		"*.cn":               "*.cn",
		"intranet":           "intranet",
		"1.2.3.4":            "1.2.3.4",
		"::ffff:1.2.3.4":     "1.2.3.4",
		"2001:DB8:0:0::1":    "[2001:db8::1]",
		"[2001:db8::1]":      "[2001:db8::1]",
		"xn--fiqs8s.example": "xn--fiqs8s.example",
	}
	for in, want := range ok {
		got, err := normalizeRuleTarget(in)
		if err != nil || got != want {
			t.Errorf("normalizeRuleTarget(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "1.2.3.0/24", "a..b", "*.*.x.com", "a*.x.com", "-bad.com", "a b.com", "*."} {
		if got, err := normalizeRuleTarget(in); err == nil {
			t.Errorf("normalizeRuleTarget(%q) = %q, want error", in, got)
		}
	}
}

func newTestEnv(t *testing.T, fileContent string) (rulesEnv, *stats.Counters, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.json")
	if fileContent != "" {
		if err := os.WriteFile(path, []byte(fileContent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := stats.NewCounters()
	port, err := c.ListenAndServe(0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	out := &bytes.Buffer{}
	return rulesEnv{path: path, port: port, out: out}, c, out
}

// The file the CLI writes is byte-identical to the golden file, which the
// desktop's Rust test (rules.rs go_cli_golden_is_serde_canonical) checks is
// exactly what serde_json::to_string_pretty(RuleSet) produces.
func TestRulesEditMatchesRustGolden(t *testing.T) {
	in, _ := os.ReadFile("testdata/rules_legacy_input.json")
	golden, _ := os.ReadFile("testdata/rules_golden.json")
	env, _, _ := newTestEnv(t, string(in))
	for _, a := range [][2]string{
		{"Example.COM.", "direct"},
		{"*.EastMoney.com", "direct"},
		{"1.2.3.4", "blocked"},
		{"2001:db8::1", "tunnel"},
	} {
		if err := rulesAdd(env, a[0], a[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := rulesRemove(env, "gone.com"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(env.path)
	if !bytes.Equal(got, golden) {
		t.Fatalf("rules.json differs from golden:\n%s", got)
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(env.path), "*tmp*")); len(m) != 0 {
		t.Fatalf("temp files left behind: %v", m)
	}

	// The tunnel's table after the edits is the golden /routes table; the Rust
	// test checks the desktop pushes the same table after reloading the file.
	live, err := getLiveRoutes(env.port)
	if err != nil {
		t.Fatal(err)
	}
	gotRoutes, _ := json.Marshal(live)
	wantRoutes, _ := os.ReadFile("testdata/rules_golden_routes.json")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		var b bytes.Buffer
		json.Indent(&b, gotRoutes, "", "  ")
		os.WriteFile("testdata/rules_golden_routes.json", b.Bytes(), 0o644)
		return
	}
	var a, b any
	json.Unmarshal(gotRoutes, &a)
	json.Unmarshal(wantRoutes, &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("tunnel /routes = %s, want golden %s", gotRoutes, wantRoutes)
	}
}

func TestRulesKeepsUnknownFields(t *testing.T) {
	env, _, _ := newTestEnv(t, `{"rules":{},"ruleGroups":[{"id":"g","name":"G","domains":["x.com"],"route":{"kind":"blocked"},"color":"red"}],"finalRoute":{"kind":"tunnel"},"knownHosts":[],"futureField":{"a":[1,2]},"aaa":true}`)
	env.port = 0
	if err := rulesAdd(env, "x.org", "direct"); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	data, _ := os.ReadFile(env.path)
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["aaa"] != true || got["futureField"] == nil {
		t.Fatalf("unknown top-level fields lost: %s", data)
	}
	if g := got["ruleGroups"].([]any)[0].(map[string]any); g["color"] != "red" {
		t.Fatalf("unknown rule-group field lost: %s", data)
	}
	if !strings.Contains(string(data), `"x.org": {`) {
		t.Fatalf("rule missing: %s", data)
	}
}

// add/rm keep rules.json and the running tunnel's /routes table identical, and
// the tunnel routes accordingly.
func TestRulesAddRemoveSyncsTunnel(t *testing.T) {
	golden, _ := os.ReadFile("testdata/rules_golden.json")
	env, c, out := newTestEnv(t, string(golden))

	if err := rulesAdd(env, "netflix.com", "tunnel"); err != nil {
		t.Fatal(err)
	}
	if err := rulesAdd(env, "*.example.com", "blocked"); err != nil {
		t.Fatal(err)
	}
	if err := rulesRemove(env, "bare.com"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "tunnel: applied") {
		t.Fatalf("output: %s", out)
	}

	doc, err := loadRulesDoc(env.path)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := doc.routeTable()
	live, err := getLiveRoutes(env.port)
	if err != nil {
		t.Fatal(err)
	}
	if d := diffRouteTables(want, live); len(d) != 0 {
		t.Fatalf("file and tunnel differ: %v", d)
	}
	for host, kind := range map[string]stats.RouteKind{
		"a.example.com": stats.RouteBlocked,
		"netflix.com":   stats.RouteTunnel,
		"bare.com":      stats.RouteDirect, // removed → final (direct in golden)
		"www.baidu.com": stats.RouteDirect, // rule group
	} {
		if got := c.LookupRouteMode("9.9.9.9:443", host).Kind; got != kind {
			t.Errorf("route(%s) = %s, want %s", host, got, kind)
		}
	}
	if got := c.LookupRouteMode("[2001:db8::1]:443", "").Kind; got != stats.RouteTunnel {
		t.Errorf("IPv6 rule not matched: %s", got)
	}
	if got := c.LookupRouteMode("1.2.3.4:443", "").Kind; got != stats.RouteBlocked {
		t.Errorf("IPv4 rule not matched: %s", got)
	}

	// list reports in sync, then out of sync after the tunnel table drifts.
	out.Reset()
	if err := rulesList(env, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "in sync with rules.json") {
		t.Fatalf("list: %s", out)
	}
	live.Overrides["drift.com"] = stats.RouteMode{Kind: stats.RouteDirect}
	if _, err := postLiveRoutes(env.port, live); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := rulesList(env, true); err != nil {
		t.Fatal(err)
	}
	var lj rulesListJSON
	if err := json.Unmarshal(out.Bytes(), &lj); err != nil {
		t.Fatal(err)
	}
	if lj.InSync == nil || *lj.InSync || len(lj.Diff) != 1 || !strings.Contains(lj.Diff[0], "drift.com") {
		t.Fatalf("list json: %s", out)
	}
	if err := rulesRemove(env, "nope.com"); err == nil {
		t.Fatal("rm of a missing rule should fail")
	}
}

// Without rules.json (tunnel started without the desktop app) only the live
// table changes, and the output says so.
func TestRulesRuntimeOnly(t *testing.T) {
	env, c, out := newTestEnv(t, "")
	if err := rulesAdd(env, "x.com", "direct"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(env.path); !os.IsNotExist(err) {
		t.Fatal("rules.json must not be created")
	}
	if c.LookupRouteMode("1.1.1.1:443", "x.com").Kind != stats.RouteDirect {
		t.Fatal("live table not updated")
	}
	if !strings.Contains(out.String(), "only the running tunnel was changed") {
		t.Fatalf("output: %s", out)
	}
	env.port = 0
	if err := rulesAdd(env, "y.com", "direct"); err == nil || !strings.Contains(err.Error(), "no rules.json") {
		t.Fatalf("want no-rules.json error, got %v", err)
	}
	// --rules-file pointing at a missing file is an error, not runtime-only.
	env.explicit = true
	if err := rulesAdd(env, "y.com", "direct"); err == nil {
		t.Fatal("explicit missing file should fail")
	}
}
