package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hoveychen/netferry/relay/internal/stats"
	"github.com/hoveychen/netferry/relay/internal/store"
)

const rulesUsage = `usage: netferry-tunnel rules <list|add|rm> [flags] [args]

Read and change the per-host routing rules: which hosts / IPs go through the
tunnel, connect directly, or are blocked.

  rules list                          show rules.json and whether the running
                                      tunnel uses the same table
  rules add <target> <route>          add or replace one rule
  rules rm <target>                   remove one rule

<target> is an exact host (example.com — the apex only), a wildcard
(*.example.com — every subdomain, not the apex), or a single IP
(1.2.3.4, 2001:db8::1). <route> is direct, tunnel or blocked.

Per-host rules win over rule groups, which win over the final route. Rules are
saved to the desktop app's rules.json (the desktop UI picks the change up) and
pushed to the running tunnel so they apply to new connections immediately.
Without a rules.json (tunnel started without the desktop app) only the running
tunnel is changed and the change is lost when it restarts.

flags:
`

// rulesEnv is where the `rules` subcommand reads and writes.
type rulesEnv struct {
	path     string // rules.json path
	explicit bool   // path came from --rules-file
	port     int    // stats port, 0 when unknown
	out      io.Writer
}

// errTunnelUnreachable marks "no tunnel is listening" as opposed to a tunnel that
// answered with an error.
var errTunnelUnreachable = errors.New("tunnel not running")

func runRules(args []string) {
	fs := flag.NewFlagSet("netferry-tunnel rules", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), rulesUsage)
		fs.PrintDefaults()
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fs.SetOutput(os.Stdout)
		fs.Usage()
		return
	}
	sub, args := args[0], args[1:]
	rulesFile := fs.String("rules-file", "", "rules.json to edit (default: the desktop app's data directory, $NETFERRY_DATA_DIR overrides it)")
	port := fs.Int("port", 0, "stats server port (default: $NETFERRY_STATS_PORT, then the port cache)")
	asJSON := fs.Bool("json", false, "list: print JSON")
	pos := parseInterspersed(fs, args)

	env := rulesEnv{path: *rulesFile, explicit: *rulesFile != "", port: resolveStatsPort(*port), out: os.Stdout}
	if env.path == "" {
		p, err := store.RulesFilePath()
		if err != nil {
			fatalf("rules: locate rules.json: %v", err)
		}
		env.path = p
	}

	var err error
	switch sub {
	case "list", "ls":
		if len(pos) != 0 {
			fatalf("rules list takes no arguments")
		}
		err = rulesList(env, *asJSON)
	case "add", "set":
		if len(pos) != 2 {
			fatalf("usage: netferry-tunnel rules add <host|IP|*.suffix> direct|tunnel|blocked")
		}
		err = rulesAdd(env, pos[0], pos[1])
	case "rm", "remove", "del":
		if len(pos) != 1 {
			fatalf("usage: netferry-tunnel rules rm <host|IP|*.suffix>")
		}
		err = rulesRemove(env, pos[0])
	default:
		fs.Usage()
		os.Exit(2)
	}
	if err != nil {
		fatalf("rules: %v", err)
	}
}

// parseInterspersed parses flags anywhere among the arguments (agents tend to
// append --port after the positionals) and returns the positionals.
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return pos
		}
		if args[0] == "--" {
			return append(pos, args[1:]...)
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// resolveStatsPort applies the same lookup order as `conns`.
func resolveStatsPort(flagPort int) int {
	if flagPort != 0 {
		return flagPort
	}
	if s := os.Getenv("NETFERRY_STATS_PORT"); s != "" {
		if p, _ := strconv.Atoi(s); p != 0 {
			return p
		}
	}
	return loadPortCache().StatsPort
}

// ── tunnel /routes ──────────────────────────────────────────────────────────

func routesRequest(port int, method string, body io.Reader) (stats.RouteTable, error) {
	if port == 0 {
		return stats.RouteTable{}, errTunnelUnreachable
	}
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d/routes", port), body)
	if err != nil {
		return stats.RouteTable{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	hc := http.Client{Timeout: 5 * time.Second}
	res, err := hc.Do(req)
	if err != nil {
		return stats.RouteTable{}, fmt.Errorf("%w (port %d): %v", errTunnelUnreachable, port, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		return stats.RouteTable{}, fmt.Errorf("tunnel /routes: %s: %s", res.Status, strings.TrimSpace(string(data)))
	}
	var t stats.RouteTable
	if err := json.Unmarshal(data, &t); err != nil {
		return stats.RouteTable{}, fmt.Errorf("decode tunnel /routes: %w", err)
	}
	return stats.NormalizeRouteTable(t), nil
}

func getLiveRoutes(port int) (stats.RouteTable, error) {
	return routesRequest(port, http.MethodGet, nil)
}

func postLiveRoutes(port int, t stats.RouteTable) (stats.RouteTable, error) {
	body, err := json.Marshal(t)
	if err != nil {
		return stats.RouteTable{}, err
	}
	return routesRequest(port, http.MethodPost, bytes.NewReader(body))
}

// ── add / rm ────────────────────────────────────────────────────────────────

func rulesAdd(env rulesEnv, target, route string) error {
	key, err := normalizeRuleTarget(target)
	if err != nil {
		return err
	}
	kind, err := parseRouteKind(route)
	if err != nil {
		return err
	}
	return rulesEdit(env, key, func(rules map[string]string) (string, error) {
		old, had := rules[key]
		rules[key] = kind
		switch {
		case !had:
			return fmt.Sprintf("added %s → %s", key, kind), nil
		case old == kind:
			return fmt.Sprintf("unchanged %s → %s (already set)", key, kind), nil
		default:
			return fmt.Sprintf("changed %s: %s → %s", key, old, kind), nil
		}
	})
}

func rulesRemove(env rulesEnv, target string) error {
	key, err := normalizeRuleTarget(target)
	if err != nil {
		// Allow removing a malformed legacy key verbatim.
		key = strings.TrimSpace(target)
	}
	return rulesEdit(env, key, func(rules map[string]string) (string, error) {
		k := key
		if _, ok := rules[k]; !ok {
			if _, ok := rules[strings.TrimSpace(target)]; !ok {
				return "", fmt.Errorf("no rule for %s", key)
			}
			k = strings.TrimSpace(target)
		}
		old := rules[k]
		delete(rules, k)
		return fmt.Sprintf("removed %s (was %s)", k, old), nil
	})
}

// rulesEdit applies edit to rules.json (when it exists) and pushes the result
// to the running tunnel; without rules.json it edits the tunnel's live table.
func rulesEdit(env rulesEnv, key string, edit func(map[string]string) (string, error)) error {
	doc, err := loadRulesDoc(env.path)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist) && !env.explicit:
		return rulesEditLive(env, edit)
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("--rules-file %s does not exist", env.path)
	default:
		return err
	}

	rules := map[string]string{}
	for k, v := range doc.rules {
		rules[k] = store.NormalizeRouteKind(v.Kind)
	}
	msg, err := edit(rules)
	if err != nil {
		return err
	}
	doc.rules = map[string]store.RouteMode{}
	for k, v := range rules {
		doc.rules[k] = store.RouteMode{Kind: v}
	}
	if err := doc.save(env.path); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s\nrules.json: saved %s\n", msg, env.path)

	table, err := doc.routeTable()
	if err != nil {
		return err
	}
	if _, err := postLiveRoutes(env.port, table); err != nil {
		if errors.Is(err, errTunnelUnreachable) {
			fmt.Fprintln(env.out, "tunnel: not running — the rule applies on the next connect")
			return nil
		}
		return fmt.Errorf("rules.json saved but pushing to the tunnel failed: %w", err)
	}
	fmt.Fprintf(env.out, "tunnel: applied (port %d); existing connections keep their old route\n", env.port)
	return nil
}

func rulesEditLive(env rulesEnv, edit func(map[string]string) (string, error)) error {
	live, err := getLiveRoutes(env.port)
	if err != nil {
		if errors.Is(err, errTunnelUnreachable) {
			return fmt.Errorf("no rules.json at %s and no running tunnel to change (pass --rules-file or --port)", env.path)
		}
		return err
	}
	rules := map[string]string{}
	for k, v := range live.Overrides {
		rules[k] = string(v.Kind)
	}
	msg, err := edit(rules)
	if err != nil {
		return err
	}
	live.Overrides = map[string]stats.RouteMode{}
	for k, v := range rules {
		live.Overrides[k] = stats.RouteMode{Kind: stats.RouteKind(v)}
	}
	if _, err := postLiveRoutes(env.port, live); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s\ntunnel: applied (port %d)\n", msg, env.port)
	fmt.Fprintf(env.out, "note: no rules.json at %s (tunnel not started by the desktop app?) — only the running tunnel was changed; the rule is lost when it restarts\n", env.path)
	return nil
}

// ── list ────────────────────────────────────────────────────────────────────

type rulesListJSON struct {
	RulesFile  string            `json:"rulesFile"`
	FileExists bool              `json:"fileExists"`
	Rules      map[string]string `json:"rules"`
	RuleGroups []listGroup       `json:"ruleGroups"`
	FinalRoute string            `json:"finalRoute"`
	// Tunnel is the running tunnel's table; null when it isn't running.
	Tunnel *stats.RouteTable `json:"tunnel"`
	// InSync: the tunnel's table equals rules.json's (null when either is missing).
	InSync *bool    `json:"inSync"`
	Diff   []string `json:"diff,omitempty"`
}

type listGroup struct {
	Name    string   `json:"name"`
	Route   string   `json:"route"`
	Domains []string `json:"domains"`
}

func rulesList(env rulesEnv, asJSON bool) error {
	out := rulesListJSON{RulesFile: env.path, Rules: map[string]string{}}
	var fileTable *stats.RouteTable
	doc, err := loadRulesDoc(env.path)
	switch {
	case err == nil:
		out.FileExists = true
		t, err := doc.routeTable()
		if err != nil {
			return err
		}
		fileTable = &t
		for k, v := range doc.rules {
			out.Rules[k] = store.NormalizeRouteKind(v.Kind)
		}
		var groups []struct {
			Name    string          `json:"name"`
			Domains []string        `json:"domains"`
			Route   store.RouteMode `json:"route"`
		}
		json.Unmarshal(doc.field("ruleGroups"), &groups)
		for _, g := range groups {
			out.RuleGroups = append(out.RuleGroups, listGroup{Name: g.Name, Route: g.Route.Kind, Domains: append([]string{}, g.Domains...)})
		}
		out.FinalRoute = string(t.Final.Kind)
	case errors.Is(err, os.ErrNotExist):
	default:
		return err
	}

	live, lerr := getLiveRoutes(env.port)
	if lerr == nil {
		out.Tunnel = &live
		if fileTable != nil {
			out.Diff = diffRouteTables(*fileTable, live)
			in := len(out.Diff) == 0
			out.InSync = &in
		}
	} else if !errors.Is(lerr, errTunnelUnreachable) {
		return lerr
	}

	if asJSON {
		enc := json.NewEncoder(env.out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(out)
	}
	printRulesList(env, out)
	return nil
}

func printRulesList(env rulesEnv, r rulesListJSON) {
	w := env.out
	if !r.FileExists {
		fmt.Fprintf(w, "rules.json: not found at %s (desktop app not installed, or tunnel started without it)\n", r.RulesFile)
		if r.Tunnel != nil {
			fmt.Fprintf(w, "tunnel (port %d) rules — runtime only:\n", env.port)
			printOverrides(w, liveOverrides(*r.Tunnel))
			fmt.Fprintf(w, "rule groups: %d   final: %s\n", len(r.Tunnel.Groups), r.Tunnel.Final.Kind)
		} else {
			fmt.Fprintln(w, "tunnel: not running")
		}
		return
	}
	fmt.Fprintf(w, "rules.json: %s\n", r.RulesFile)
	fmt.Fprintf(w, "per-host rules (%d):\n", len(r.Rules))
	printOverrides(w, r.Rules)
	fmt.Fprintf(w, "rule groups (%d, first match wins):\n", len(r.RuleGroups))
	for i, g := range r.RuleGroups {
		preview := strings.Join(g.Domains, ", ")
		if len(g.Domains) > 3 {
			preview = strings.Join(g.Domains[:3], ", ") + ", …"
		}
		fmt.Fprintf(w, "  %d. %s → %s  (%d domains: %s)\n", i+1, g.Name, g.Route, len(g.Domains), preview)
	}
	fmt.Fprintf(w, "final route: %s\n", r.FinalRoute)
	switch {
	case r.Tunnel == nil:
		fmt.Fprintln(w, "tunnel: not running")
	case r.InSync != nil && *r.InSync:
		fmt.Fprintf(w, "tunnel (port %d): in sync with rules.json\n", env.port)
	default:
		fmt.Fprintf(w, "tunnel (port %d): OUT OF SYNC with rules.json:\n", env.port)
		for _, d := range r.Diff {
			fmt.Fprintf(w, "  %s\n", d)
		}
	}
}

func liveOverrides(t stats.RouteTable) map[string]string {
	m := map[string]string{}
	for k, v := range t.Overrides {
		m[k] = string(v.Kind)
	}
	return m
}

func printOverrides(w io.Writer, rules map[string]string) {
	if len(rules) == 0 {
		fmt.Fprintln(w, "  (none)")
		return
	}
	keys := make([]string, 0, len(rules))
	for k := range rules {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, k := range keys {
		fmt.Fprintf(tw, "  %s\t%s\n", k, rules[k])
	}
	tw.Flush()
}

// diffRouteTables lists how live differs from want (both normalized).
func diffRouteTables(want, live stats.RouteTable) []string {
	var d []string
	keys := map[string]bool{}
	for k := range want.Overrides {
		keys[k] = true
	}
	for k := range live.Overrides {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		wv, wok := want.Overrides[k]
		lv, lok := live.Overrides[k]
		switch {
		case wok && !lok:
			d = append(d, fmt.Sprintf("%s: rules.json %s, tunnel has no rule", k, wv.Kind))
		case !wok && lok:
			d = append(d, fmt.Sprintf("%s: tunnel %s, not in rules.json", k, lv.Kind))
		case wv != lv:
			d = append(d, fmt.Sprintf("%s: rules.json %s, tunnel %s", k, wv.Kind, lv.Kind))
		}
	}
	if !reflect.DeepEqual(normGroups(want.Groups), normGroups(live.Groups)) {
		d = append(d, fmt.Sprintf("rule groups differ (rules.json %d, tunnel %d)", len(want.Groups), len(live.Groups)))
	}
	if want.Final != live.Final {
		d = append(d, fmt.Sprintf("final route: rules.json %s, tunnel %s", want.Final.Kind, live.Final.Kind))
	}
	return d
}

func normGroups(gs []stats.RouteGroup) []stats.RouteGroup {
	out := make([]stats.RouteGroup, len(gs))
	for i, g := range gs {
		out[i] = stats.RouteGroup{Domains: append([]string{}, g.Domains...), Route: g.Route}
	}
	return out
}
