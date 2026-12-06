package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/hoveychen/netferry/relay/internal/speedtest"
	"github.com/hoveychen/netferry/relay/internal/stats"
)

func fp(v float64) *float64 { return &v }

// The text format is read by agents; changing it is a breaking change.
func TestPrintSpeedtestGolden(t *testing.T) {
	r := speedtest.Result{
		Target: "https://cdn.example.com/100mb.bin", Host: "cdn.example.com", Port: 443,
		URL: "https://cdn.example.com/100mb.bin", TLS: true, Probe: "http", DurationMs: 5000,
		Paths: []speedtest.PathResult{
			{Mode: "direct", OK: true, RemoteAddr: "93.184.216.34:443", DNSMs: fp(12.3), ConnectMs: fp(35.1), TLSMs: fp(80.2),
				FirstByteMs: fp(160.4), HTTPStatus: 200, DownloadBytes: 3355443, DownloadMs: fp(5000.4), DownloadBytesPerSec: 671033},
			{Mode: "tunnel", OK: true, TLSMs: fp(210), FirstByteMs: fp(350.2), HTTPStatus: 200,
				DownloadBytes: 13421772, DownloadMs: fp(5001), DownloadBytesPerSec: 2683817,
				Notes: []string{"tunnel connect is not acknowledged by the mux protocol; it is folded into tlsMs / firstByteMs"}},
		},
		Verdict: speedtest.Verdict{Faster: "tunnel", Basis: "download", Ratio: 4, Summary: "tunnel is 4.0x faster: download direct 5.37Mbps vs tunnel 21.47Mbps"},
	}
	var b bytes.Buffer
	printSpeedtest(&b, r)
	want := `# speedtest https://cdn.example.com/100mb.bin -> cdn.example.com:443 tls probe=http download<=5s
MODE    RESULT  DNS     CONNECT  TLS      FIRST_BYTE  HTTP  DOWNLOAD      RATE
direct  ok      12.3ms  35.1ms   80.2ms   160.4ms     200   3.2MB/5.00s   5.37Mbps
tunnel  ok      -       -        210.0ms  350.2ms     200   12.8MB/5.00s  21.47Mbps
verdict: tunnel is 4.0x faster: download direct 5.37Mbps vs tunnel 21.47Mbps
# direct: remote=93.184.216.34:443
# tunnel: tunnel connect is not acknowledged by the mux protocol; it is folded into tlsMs / firstByteMs
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestPrintSpeedtestFailure(t *testing.T) {
	r := speedtest.Result{
		Target: "1.2.3.4", Host: "1.2.3.4", Port: 443, TLS: true, Probe: "http",
		Paths: []speedtest.PathResult{
			{Mode: "direct", ErrorStage: "connect", Error: "dial tcp 1.2.3.4:443: i/o timeout", RemoteAddr: "1.2.3.4:443"},
			{Mode: "tunnel", OK: true, TLSMs: fp(90), FirstByteMs: fp(200), HTTPStatus: 301, CertError: "x509: certificate is valid for a.com, not 1.2.3.4"},
		},
		Verdict: speedtest.Verdict{Faster: "tunnel", Summary: "direct failed (connect); only the tunnel works"},
	}
	var b bytes.Buffer
	printSpeedtest(&b, r)
	out := b.String()
	for _, s := range []string{
		"direct  FAIL:connect  -    -        -       -           -     -         -",
		"verdict: direct failed (connect); only the tunnel works",
		"# direct: error[connect]: dial tcp 1.2.3.4:443: i/o timeout",
		`# tunnel: cert_error="x509: certificate is valid for a.com, not 1.2.3.4"`,
	} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q in:\n%s", s, out)
		}
	}
}

// End to end through the real stats server route the CLI talks to.
func TestSpeedtestThroughStatsServer(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Repeat("z", 4096))
	}))
	defer target.Close()

	c := stats.NewCounters()
	defer c.Close()
	port, err := c.ListenAndServe(0)
	if err != nil {
		t.Fatal(err)
	}
	statsURL := "http://127.0.0.1:" + strconv.Itoa(port) + "/speedtest"
	post := func(req speedtest.Request) *http.Response {
		body, _ := json.Marshal(req)
		res, err := http.Post(statsURL, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	res := post(speedtest.Request{Target: target.URL})
	res.Body.Close()
	if res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("before the tunnel is up: %d", res.StatusCode)
	}

	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	c.SetSpeedTestHandler(speedtest.NewHandler(speedtest.Dialers{
		Direct: dial,
		Tunnel: func(ctx context.Context, host string, port int) (net.Conn, error) {
			return dial(ctx, net.JoinHostPort(host, strconv.Itoa(port)))
		},
	}))
	res = post(speedtest.Request{Target: target.URL + "/f", DurationMs: 1000})
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	var r speedtest.Result
	if err := json.NewDecoder(res.Body).Decode(&r); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	printSpeedtest(&b, r)
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if len(lines) < 5 || !strings.HasPrefix(lines[2], "direct  ok") || !strings.HasPrefix(lines[3], "tunnel  ok") || !strings.HasPrefix(lines[4], "verdict: ") {
		t.Fatalf("output:\n%s", b.String())
	}
	if !strings.Contains(lines[2], "4.0KB/") || !strings.Contains(lines[2], "(all)") {
		t.Errorf("direct row lacks the download: %s", lines[2])
	}
	if got := c.ActiveTCP.Load() + int32(c.TotalTCP.Load()); got != 0 {
		t.Errorf("speedtest touched connection counters: %d", got)
	}
}
