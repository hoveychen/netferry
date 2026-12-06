package speedtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hoveychen/netferry/relay/internal/mux"
)

const fakeHost = "speed.test"

// fakeDialers resolves fakeHost to 127.0.0.1 and sends the "tunnel" to the
// same local server, recording which host the tunnel was asked for.
func fakeDialers(t *testing.T, gotTunnelHost *string) Dialers {
	return Dialers{
		Resolve: func(_ context.Context, host string) ([]net.IP, error) {
			if host != fakeHost {
				return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
			}
			return []net.IP{net.ParseIP("::1"), net.ParseIP("127.0.0.1")}, nil
		},
		Direct: func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		},
		Tunnel: func(ctx context.Context, host string, port int) (net.Conn, error) {
			if gotTunnelHost != nil {
				*gotTunnelHost = host
			}
			if host == fakeHost {
				host = "127.0.0.1"
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		},
	}
}

func portOf(t *testing.T, addr string) string {
	t.Helper()
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRunHTTPSDownloadBothPaths(t *testing.T) {
	blob := bytes.Repeat([]byte("x"), 2<<20)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/blob" || r.Host != fakeHost+":"+portOf(t, r.Host) {
			http.Error(w, "bad request "+r.Host+r.URL.Path, 400)
			return
		}
		w.Write(blob)
	}))
	defer srv.Close()

	var tunnelHost string
	url := "https://" + fakeHost + ":" + portOf(t, srv.Listener.Addr().String()) + "/blob"
	res, err := Run(context.Background(), Request{Target: url}, fakeDialers(t, &tunnelHost))
	if err != nil {
		t.Fatal(err)
	}
	if !res.TLS || res.Probe != "http" || res.DurationMs != DefaultDuration.Milliseconds() {
		t.Fatalf("result header = %+v", res)
	}
	if len(res.Paths) != 2 || res.Paths[0].Mode != ModeDirect || res.Paths[1].Mode != ModeTunnel {
		t.Fatalf("paths = %+v", res.Paths)
	}
	if tunnelHost != fakeHost {
		t.Errorf("tunnel was asked for %q, want the name %q (remote resolution)", tunnelHost, fakeHost)
	}
	for _, p := range res.Paths {
		if !p.OK {
			t.Fatalf("%s failed: %s %s", p.Mode, p.ErrorStage, p.Error)
		}
		if p.HTTPStatus != 200 || p.DownloadBytes != int64(len(blob)) || !p.DownloadComplete {
			t.Errorf("%s: status=%d bytes=%d complete=%v", p.Mode, p.HTTPStatus, p.DownloadBytes, p.DownloadComplete)
		}
		if p.TLSMs == nil || p.FirstByteMs == nil || p.DownloadMs == nil || p.DownloadBytesPerSec <= 0 {
			t.Errorf("%s: missing timings %+v", p.Mode, p)
		}
		if p.CertError == "" {
			t.Errorf("%s: self-signed cert should be reported in certError", p.Mode)
		}
	}
	direct, tunnel := res.Paths[0], res.Paths[1]
	if direct.DNSMs == nil || direct.ConnectMs == nil || direct.RemoteAddr != "127.0.0.1:"+portOf(t, srv.Listener.Addr().String()) {
		t.Errorf("direct: dns=%v connect=%v remote=%q (IPv4 preferred)", direct.DNSMs, direct.ConnectMs, direct.RemoteAddr)
	}
	if tunnel.DNSMs != nil || tunnel.ConnectMs != nil || tunnel.RemoteAddr != "" || len(tunnel.Notes) == 0 {
		t.Errorf("tunnel must not report local dns/connect: %+v", tunnel)
	}
	if res.Verdict.Basis != "download" || res.Verdict.Faster == "" || res.Verdict.Summary == "" {
		t.Errorf("verdict = %+v", res.Verdict)
	}
}

func TestRunDownloadIsCappedByDuration(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := bytes.Repeat([]byte("y"), 1024)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	}))
	defer srv.Close()

	t0 := time.Now()
	res, err := Run(context.Background(), Request{Target: srv.URL + "/endless", Modes: []string{"direct"}, DurationMs: 300}, fakeDialers(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(t0); el > 3*time.Second {
		t.Fatalf("took %s; the 300ms cap did not hold", el)
	}
	p := res.Paths[0]
	if !p.OK || p.DownloadComplete || p.DownloadBytes == 0 || *p.DownloadMs < 250 || *p.DownloadMs > 1500 {
		t.Fatalf("capped download = ok:%v complete:%v bytes:%d ms:%v err:%s", p.OK, p.DownloadComplete, p.DownloadBytes, *p.DownloadMs, p.Error)
	}
	if res.Verdict.Summary == "" {
		t.Error("single path still needs a verdict summary")
	}
}

func TestRunBannerProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("SSH-2.0-fake\r\n"))
			time.Sleep(100 * time.Millisecond)
			c.Close()
		}
	}()
	res, err := Run(context.Background(), Request{Target: ln.Addr().String()}, fakeDialers(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if res.Probe != "banner" || res.TLS || res.URL != "" {
		t.Fatalf("header = %+v", res)
	}
	for _, p := range res.Paths {
		if !p.OK || p.FirstByteMs == nil || p.HTTPStatus != 0 {
			t.Errorf("%s: %+v", p.Mode, p)
		}
	}
	if res.Verdict.Basis != "firstByte" {
		t.Errorf("verdict basis = %q", res.Verdict.Basis)
	}
}

func TestRunSilentServerIsNotAnError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(io.Discard, c); c.Close() }()
		}
	}()
	res, _ := Run(context.Background(), Request{Target: ln.Addr().String(), Modes: []string{"direct"}}, fakeDialers(t, nil))
	p := res.Paths[0]
	if !p.OK || p.FirstByteMs != nil || len(p.Notes) == 0 {
		t.Fatalf("silent server: %+v", p)
	}
}

// remoteErrConn behaves like a mux channel whose server failed to dial.
type remoteErrConn struct{ net.Conn }

func (remoteErrConn) Read([]byte) (int, error) {
	return 0, &mux.RemoteError{Msg: "dial tcp 10.9.9.9:443: connect: connection refused"}
}
func (remoteErrConn) Write(p []byte) (int, error)      { return len(p), nil }
func (remoteErrConn) Close() error                     { return nil }
func (remoteErrConn) SetDeadline(time.Time) error      { return nil }
func (remoteErrConn) SetReadDeadline(time.Time) error  { return nil }
func (remoteErrConn) SetWriteDeadline(time.Time) error { return nil }
func (remoteErrConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (remoteErrConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }

func TestRunFailuresCarryStageAndError(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closedPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	d := fakeDialers(t, nil)
	d.Tunnel = func(context.Context, string, int) (net.Conn, error) { return remoteErrConn{}, nil }

	res, err := Run(context.Background(), Request{Target: fakeHost, Port: closedPort}, d)
	if err != nil {
		t.Fatal(err)
	}
	direct, tunnel := res.Paths[0], res.Paths[1]
	if direct.OK || direct.ErrorStage != "connect" || !strings.Contains(direct.Error, "refused") {
		t.Errorf("direct = %+v", direct)
	}
	if tunnel.OK || tunnel.ErrorStage != "connect" || !strings.HasPrefix(tunnel.Error, "tunnel server: dial tcp") {
		t.Errorf("tunnel = %+v", tunnel)
	}
	if res.Verdict.Summary != "both paths failed" {
		t.Errorf("verdict = %+v", res.Verdict)
	}

	// A remote error surfacing during the TLS handshake is still "connect".
	res, _ = Run(context.Background(), Request{Target: fakeHost, Modes: []string{"tunnel"}}, d)
	if p := res.Paths[0]; p.ErrorStage != "connect" || !strings.HasPrefix(p.Error, "tunnel server:") {
		t.Errorf("tls-time remote error = %+v", p)
	}

	// Unresolvable name on the direct path.
	res, _ = Run(context.Background(), Request{Target: "nope.invalid", Modes: []string{"direct"}}, d)
	if p := res.Paths[0]; p.ErrorStage != "dns" || p.DNSMs == nil || !strings.Contains(p.Error, "no such host") {
		t.Errorf("dns failure = %+v", p)
	}

	// Tunnel dialer itself failing (e.g. mux closed).
	d.Tunnel = func(context.Context, string, int) (net.Conn, error) { return nil, errors.New("mux: client closed") }
	res, _ = Run(context.Background(), Request{Target: "1.2.3.4", Modes: []string{"tunnel"}}, d)
	if p := res.Paths[0]; p.ErrorStage != "connect" || p.Error != "mux: client closed" {
		t.Errorf("tunnel dial failure = %+v", p)
	}
}

func TestParseRequest(t *testing.T) {
	cases := []struct {
		req       Request
		host      string
		port      int
		tls, http bool
		dur       time.Duration
		modes     string
		errSub    string
	}{
		{req: Request{Target: "example.com"}, host: "example.com", port: 443, tls: true, http: true, modes: "direct,tunnel"},
		{req: Request{Target: "example.com", Port: 80}, host: "example.com", port: 80, http: true, modes: "direct,tunnel"},
		{req: Request{Target: "1.2.3.4:22", Modes: []string{"Tunnel", "tunnel"}}, host: "1.2.3.4", port: 22, modes: "tunnel"},
		{req: Request{Target: "[2001:db8::1]:8443"}, host: "2001:db8::1", port: 8443, modes: "direct,tunnel"},
		{req: Request{Target: "2001:db8::1"}, host: "2001:db8::1", port: 443, tls: true, http: true, modes: "direct,tunnel"},
		{req: Request{Target: "https://a.com/x?y=1"}, host: "a.com", port: 443, tls: true, http: true, dur: DefaultDuration, modes: "direct,tunnel"},
		{req: Request{Target: "http://a.com:8080/", DurationMs: 3_600_000}, host: "a.com", port: 8080, http: true, dur: MaxDuration, modes: "direct,tunnel"},
		{req: Request{Target: "http://a.com/", DurationMs: 1500}, host: "a.com", port: 80, http: true, dur: 1500 * time.Millisecond, modes: "direct,tunnel"},
		{req: Request{Target: ""}, errSub: "required"},
		{req: Request{Target: "a.com/path"}, errSub: "without a scheme"},
		{req: Request{Target: "ftp://a.com"}, errSub: "scheme"},
		{req: Request{Target: "https://a.com", Port: 8443}, errSub: "conflicts"},
		{req: Request{Target: "a.com:22", Port: 23}, errSub: "conflicts"},
		{req: Request{Target: "a.com", Modes: []string{"vpn"}}, errSub: "unknown mode"},
		{req: Request{Target: "a.com", Port: 70000}, errSub: "range"},
		{req: Request{Target: "http://a.com", DurationMs: -1}, errSub: "negative"},
	}
	for _, c := range cases {
		tg, modes, dur, err := parseRequest(c.req)
		if c.errSub != "" {
			if err == nil || !strings.Contains(err.Error(), c.errSub) {
				t.Errorf("%+v: err = %v, want %q", c.req, err, c.errSub)
			}
			continue
		}
		if err != nil {
			t.Errorf("%+v: %v", c.req, err)
			continue
		}
		if tg.host != c.host || tg.port != c.port || tg.tls != c.tls || tg.http != c.http || dur != c.dur || strings.Join(modes, ",") != c.modes {
			t.Errorf("%+v: got host=%s port=%d tls=%v http=%v dur=%s modes=%v", c.req, tg.host, tg.port, tg.tls, tg.http, dur, modes)
		}
	}
}

func f(v float64) *float64 { return &v }

func TestVerdict(t *testing.T) {
	cases := []struct {
		d, tn       PathResult
		faster      string
		basis       string
		summaryPart string
	}{
		{PathResult{Mode: "direct", OK: true, DownloadBytesPerSec: 1e6, FirstByteMs: f(500)},
			PathResult{Mode: "tunnel", OK: true, DownloadBytesPerSec: 4e6, FirstByteMs: f(100)},
			"tunnel", "download", "tunnel is 4.0x faster: download direct 8.00Mbps vs tunnel 32.00Mbps"},
		{PathResult{Mode: "direct", OK: true, FirstByteMs: f(100)},
			PathResult{Mode: "tunnel", OK: true, FirstByteMs: f(110)},
			"similar", "firstByte", "similar: first byte direct 100ms vs tunnel 110ms"},
		{PathResult{Mode: "direct", OK: true, FirstByteMs: f(0.4)},
			PathResult{Mode: "tunnel", OK: true, FirstByteMs: f(40.8)},
			"direct", "firstByte", "first byte direct 0.4ms vs tunnel 41ms"},
		{PathResult{Mode: "direct", OK: true, FirstByteMs: f(80)},
			PathResult{Mode: "tunnel", OK: true, FirstByteMs: f(400)},
			"direct", "firstByte", "direct is 5.0x faster"},
		{PathResult{Mode: "direct", ErrorStage: "connect"},
			PathResult{Mode: "tunnel", OK: true},
			"tunnel", "", "direct failed (connect)"},
		{PathResult{Mode: "direct", OK: true},
			PathResult{Mode: "tunnel", OK: true},
			"", "", "no comparable metric"},
	}
	for i, c := range cases {
		v := verdict([]PathResult{c.d, c.tn})
		if v.Faster != c.faster || v.Basis != c.basis || !strings.Contains(v.Summary, c.summaryPart) {
			t.Errorf("case %d: %+v", i, v)
		}
	}
}

func TestHandler(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello")
	}))
	defer srv.Close()
	h := httptest.NewServer(NewHandler(fakeDialers(t, nil)))
	defer h.Close()

	res, err := http.Get(h.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d", res.StatusCode)
	}

	post := func(body string) (int, map[string]any) {
		res, err := http.Post(h.URL, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m
	}
	if code, m := post(`{"target":"a.com/x"}`); code != 400 || !strings.Contains(fmt.Sprint(m["error"]), "scheme") {
		t.Errorf("bad target = %d %v", code, m)
	}
	if code, _ := post(`not json`); code != 400 {
		t.Errorf("bad json = %d", code)
	}
	code, m := post(`{"target":"` + srv.URL + `/","durationMs":500}`)
	if code != 200 {
		t.Fatalf("valid = %d %v", code, m)
	}
	paths, _ := m["paths"].([]any)
	if len(paths) != 2 {
		t.Fatalf("paths = %v", m["paths"])
	}
	for _, p := range paths {
		pm := p.(map[string]any)
		if pm["ok"] != true || pm["httpStatus"] != float64(200) || pm["downloadBytes"] != float64(5) || pm["downloadComplete"] != true {
			t.Errorf("path = %v", pm)
		}
	}
}
