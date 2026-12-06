package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hoveychen/netferry/relay/internal/speedtest"
)

// runSpeedtest implements `netferry-tunnel speedtest`: ask the running tunnel
// to measure one destination directly and through the tunnel.
func runSpeedtest(args []string) {
	fs := flag.NewFlagSet("netferry-tunnel speedtest", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `usage: netferry-tunnel speedtest <host|IP|host:port|URL> [flags]

Compare reaching one destination directly against reaching it through the
tunnel, before adding a route rule for it. The running tunnel does the
measuring (an outside process's "direct" connection would be captured by the
tunnel), so the tunnel must be connected. Route rules are ignored: each mode
is forced.

Per mode: direct DNS lookup, TCP connect (direct only: the tunnel does not
acknowledge the remote connect), TLS handshake (port 443 / https), and
first_byte = total time from start to the first response byte (comparable
across modes). Ports 80/443 and URLs get an HTTP GET; other ports wait 2s for
the server to speak. A URL also gets a download capped by --duration.

flags:
`)
		fs.PrintDefaults()
	}
	var (
		port     = fs.Int("port", 0, "destination port for a host / IP target (default 443)")
		modes    = fs.String("mode", "direct,tunnel", "modes to measure, in order: direct, tunnel")
		duration = fs.Duration("duration", speedtest.DefaultDuration, fmt.Sprintf("download time for a URL target (max %s)", speedtest.MaxDuration))
		asJSON   = fs.Bool("json", false, "print the raw JSON response")
		stats    = fs.Int("stats-port", 0, "stats server port (default: $NETFERRY_STATS_PORT, then the port cache)")
	)
	// Allow flags after the target: parse, take a positional, parse the rest.
	var targets []string
	rest := args
	for {
		fs.Parse(rest)
		if fs.NArg() == 0 {
			break
		}
		targets = append(targets, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(targets) != 1 {
		fs.Usage()
		os.Exit(2)
	}

	req := speedtest.Request{
		Target:     targets[0],
		Port:       *port,
		DurationMs: duration.Milliseconds(),
	}
	for _, m := range strings.Split(*modes, ",") {
		if m = strings.TrimSpace(m); m != "" {
			req.Modes = append(req.Modes, m)
		}
	}

	p := resolveStatsPort(*stats)
	if p == 0 {
		fatalf("speedtest: stats port unknown (no %s); pass --stats-port", portCachePath())
	}
	body, _ := json.Marshal(req)
	hc := http.Client{Timeout: speedtest.Budget(req) + 5*time.Second}
	res, err := hc.Post(fmt.Sprintf("http://127.0.0.1:%d/speedtest", p), "application/json", bytes.NewReader(body))
	if err != nil {
		fatalf("speedtest: is the tunnel running? %v", err)
	}
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		fatalf("speedtest: read response: %v", err)
	}
	if res.StatusCode == http.StatusNotFound {
		fatalf("speedtest: the running tunnel on port %d predates /speedtest; restart it with a newer build", p)
	}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			fatalf("speedtest: %s", e.Error)
		}
		fatalf("speedtest: %s: %s", res.Status, strings.TrimSpace(string(out)))
	}
	if *asJSON {
		os.Stdout.Write(out)
		return
	}
	var r speedtest.Result
	if err := json.Unmarshal(out, &r); err != nil {
		fatalf("speedtest: decode response: %v", err)
	}
	printSpeedtest(os.Stdout, r)
}

// resolveStatsPort: flag, then $NETFERRY_STATS_PORT, then the port cache.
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

// printSpeedtest renders one row per mode so the paths read side by side,
// then the verdict and per-mode details ("-" = not measured on that path):
//
//	# speedtest <target> -> <host>:<port> [tls] probe=<http|banner> [download<=<dur>]
//	MODE  RESULT  DNS  CONNECT  TLS  FIRST_BYTE  HTTP  DOWNLOAD  RATE
//	verdict: <summary>
//	# <mode>: <detail>
func printSpeedtest(w io.Writer, r speedtest.Result) {
	hp := fmt.Sprintf("%s:%d", r.Host, r.Port)
	if strings.Contains(r.Host, ":") {
		hp = fmt.Sprintf("[%s]:%d", r.Host, r.Port)
	}
	fmt.Fprintf(w, "# speedtest %s -> %s", r.Target, hp)
	if r.TLS {
		fmt.Fprint(w, " tls")
	}
	fmt.Fprintf(w, " probe=%s", r.Probe)
	if r.DurationMs > 0 {
		fmt.Fprintf(w, " download<=%s", fmtMs(r.DurationMs))
	}
	fmt.Fprintln(w)

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODE\tRESULT\tDNS\tCONNECT\tTLS\tFIRST_BYTE\tHTTP\tDOWNLOAD\tRATE")
	for _, p := range r.Paths {
		result := "ok"
		if !p.OK {
			result = "FAIL:" + p.ErrorStage
		}
		httpCol, dl, rate := "-", "-", "-"
		if p.HTTPStatus != 0 {
			httpCol = strconv.Itoa(p.HTTPStatus)
		}
		if p.DownloadMs != nil {
			dl = fmt.Sprintf("%s/%.2fs", fmtBytes(p.DownloadBytes), *p.DownloadMs/1000)
			if p.DownloadComplete {
				dl += "(all)"
			}
			rate = speedtest.FormatRate(p.DownloadBytesPerSec)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Mode, result,
			fmtOptMs(p.DNSMs), fmtOptMs(p.ConnectMs), fmtOptMs(p.TLSMs), fmtOptMs(p.FirstByteMs), httpCol, dl, rate)
	}
	tw.Flush()

	fmt.Fprintf(w, "verdict: %s\n", r.Verdict.Summary)
	for _, p := range r.Paths {
		if p.Error != "" {
			fmt.Fprintf(w, "# %s: error[%s]: %s\n", p.Mode, p.ErrorStage, p.Error)
		}
		if p.RemoteAddr != "" {
			fmt.Fprintf(w, "# %s: remote=%s\n", p.Mode, p.RemoteAddr)
		}
		if p.CertError != "" {
			fmt.Fprintf(w, "# %s: cert_error=%q\n", p.Mode, p.CertError)
		}
		for _, n := range p.Notes {
			fmt.Fprintf(w, "# %s: %s\n", p.Mode, n)
		}
	}
}

func fmtOptMs(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1fms", *v)
}
