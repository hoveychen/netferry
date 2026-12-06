// Package speedtest compares reaching one destination directly against
// reaching it through the tunnel. It runs inside the tunnel process: an
// external process would have its "direct" connection captured by the
// transparent proxy, so only the tunnel's own (firewall-exempt) dialer can
// measure the real direct path.
package speedtest

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hoveychen/netferry/relay/internal/mux"
)

const (
	ModeDirect = "direct"
	ModeTunnel = "tunnel"

	// DefaultDuration and MaxDuration bound the download phase (URL targets).
	DefaultDuration = 5 * time.Second
	MaxDuration     = 30 * time.Second

	// phaseTimeout bounds each of DNS, connect, TLS and waiting for the
	// first response byte.
	phaseTimeout = 10 * time.Second
	// bannerWait is how long a non-HTTP probe waits for the server to speak.
	bannerWait = 2 * time.Second
)

// Request is the POST /speedtest body.
type Request struct {
	// Target is a host name, an IP, host:port, or an http(s) URL.
	Target string `json:"target"`
	// Port for a host / IP target (default 443). Must match the URL's port
	// when Target is a URL.
	Port int `json:"port,omitempty"`
	// Modes to measure, in order: "direct", "tunnel" (default both).
	Modes []string `json:"modes,omitempty"`
	// DurationMs caps the download phase of a URL target (default 5000,
	// capped at 30000).
	DurationMs int64 `json:"durationMs,omitempty"`
}

// Result is the POST /speedtest response.
type Result struct {
	Target string `json:"target"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	URL    string `json:"url,omitempty"`
	TLS    bool   `json:"tls"`
	// Probe is how the first byte is obtained: "http" sends a GET and waits
	// for the response; "banner" waits up to 2s for the server to speak.
	Probe string `json:"probe"`
	// DurationMs is the download cap actually applied (URL targets only).
	DurationMs int64        `json:"durationMs,omitempty"`
	Paths      []PathResult `json:"paths"`
	Verdict    Verdict      `json:"verdict"`
}

// PathResult is the measurement of one path. Phase timings are in ms; a nil
// timing was not measured on this path.
type PathResult struct {
	Mode  string `json:"mode"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	// ErrorStage is where it failed: dns, connect, tls, request, response,
	// download.
	ErrorStage string `json:"errorStage,omitempty"`
	// RemoteAddr is the ip:port dialed (direct only; the tunnel resolves
	// names on the server).
	RemoteAddr string `json:"remoteAddr,omitempty"`

	DNSMs     *float64 `json:"dnsMs,omitempty"`     // direct, host targets only
	ConnectMs *float64 `json:"connectMs,omitempty"` // direct only: TCP handshake
	TLSMs     *float64 `json:"tlsMs,omitempty"`     // TLS handshake
	// FirstByteMs is cumulative from the start of this path (DNS, connect,
	// TLS and server think time included) to the first response byte: the
	// one number comparable across both paths.
	FirstByteMs *float64 `json:"firstByteMs,omitempty"`
	HTTPStatus  int      `json:"httpStatus,omitempty"`
	// CertError is set when the certificate does not verify for the host.
	// The handshake is still timed; on the direct path this can indicate
	// interception.
	CertError string `json:"certError,omitempty"`

	DownloadBytes       int64    `json:"downloadBytes,omitempty"`
	DownloadMs          *float64 `json:"downloadMs,omitempty"`
	DownloadBytesPerSec int64    `json:"downloadBytesPerSec,omitempty"`
	// DownloadComplete is true when the whole body arrived before the cap.
	DownloadComplete bool `json:"downloadComplete,omitempty"`

	Notes []string `json:"notes,omitempty"`
}

// Verdict compares the two paths.
type Verdict struct {
	// Faster is "direct", "tunnel", "similar" (within 20%), or empty when
	// nothing comparable was measured.
	Faster string `json:"faster,omitempty"`
	// Basis is the metric compared: "download" or "firstByte".
	Basis string `json:"basis,omitempty"`
	// Ratio is slower / faster on that metric (≥ 1).
	Ratio   float64 `json:"ratio,omitempty"`
	Summary string  `json:"summary"`
}

// Dialers are the two paths. Tests substitute fakes.
type Dialers struct {
	// Resolve looks up host for the direct path. Nil uses net.DefaultResolver.
	Resolve func(ctx context.Context, host string) ([]net.IP, error)
	// Direct dials ip:port bypassing the tunnel's firewall capture.
	Direct func(ctx context.Context, addr string) (net.Conn, error)
	// Tunnel opens a TCP channel to host:port through the tunnel; host may be
	// a name, which the server resolves.
	Tunnel func(ctx context.Context, host string, port int) (net.Conn, error)
}

// target is a parsed Request.
type target struct {
	host       string
	ip         net.IP // non-nil for an IP literal
	port       int
	tls        bool
	http       bool
	url        string // non-empty for URL targets (download phase)
	path       string // request URI
	hostHeader string
}

// ParseRequest validates req and returns the normalised target, modes and
// download cap.
func parseRequest(req Request) (target, []string, time.Duration, error) {
	var t target
	s := strings.TrimSpace(req.Target)
	if s == "" {
		return t, nil, 0, errors.New("target is required")
	}
	if req.Port < 0 || req.Port > 65535 {
		return t, nil, 0, fmt.Errorf("port %d out of range", req.Port)
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return t, nil, 0, fmt.Errorf("bad URL: %v", err)
		}
		switch u.Scheme {
		case "https":
			t.tls, t.port = true, 443
		case "http":
			t.port = 80
		default:
			return t, nil, 0, fmt.Errorf("unsupported URL scheme %q (http or https)", u.Scheme)
		}
		t.host = u.Hostname()
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 1 || n > 65535 {
				return t, nil, 0, fmt.Errorf("bad URL port %q", p)
			}
			t.port = n
		}
		if req.Port != 0 && req.Port != t.port {
			return t, nil, 0, fmt.Errorf("port %d conflicts with the URL (port %d); put the port in the URL", req.Port, t.port)
		}
		t.http = true
		t.url = u.String()
		t.path = u.RequestURI()
		t.hostHeader = u.Host
	} else {
		if strings.ContainsAny(s, "/?#") {
			return t, nil, 0, fmt.Errorf("target %q looks like a URL without a scheme; use http:// or https://", s)
		}
		host, portStr := s, ""
		if h, p, err := net.SplitHostPort(s); err == nil {
			host, portStr = h, p
		} else {
			host = strings.TrimSuffix(strings.TrimPrefix(s, "["), "]")
		}
		t.host = host
		t.port = 443
		if req.Port != 0 {
			t.port = req.Port
		}
		if portStr != "" {
			n, err := strconv.Atoi(portStr)
			if err != nil || n < 1 || n > 65535 {
				return t, nil, 0, fmt.Errorf("bad port %q", portStr)
			}
			if req.Port != 0 && req.Port != n {
				return t, nil, 0, fmt.Errorf("port %d conflicts with %q", req.Port, s)
			}
			t.port = n
		}
		t.tls = t.port == 443
		t.http = t.port == 443 || t.port == 80
		t.path = "/"
		t.hostHeader = host
		if strings.Contains(host, ":") {
			t.hostHeader = "[" + host + "]"
		}
		if t.port != 80 && t.port != 443 {
			t.hostHeader = net.JoinHostPort(host, strconv.Itoa(t.port))
		}
	}
	if t.host == "" {
		return t, nil, 0, fmt.Errorf("target %q has no host", s)
	}
	t.ip = net.ParseIP(t.host)

	modes := req.Modes
	if len(modes) == 0 {
		modes = []string{ModeDirect, ModeTunnel}
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range modes {
		m = strings.ToLower(strings.TrimSpace(m))
		if m != ModeDirect && m != ModeTunnel {
			return t, nil, 0, fmt.Errorf("unknown mode %q (direct or tunnel)", m)
		}
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}

	var dur time.Duration
	if t.url != "" {
		if req.DurationMs < 0 {
			return t, nil, 0, errors.New("durationMs must not be negative")
		}
		dur = time.Duration(req.DurationMs) * time.Millisecond
		if dur == 0 {
			dur = DefaultDuration
		}
		if dur > MaxDuration {
			dur = MaxDuration
		}
	}
	return t, out, dur, nil
}

// Budget is the worst-case wall time of one Run for the given request; the
// HTTP handler and the CLI size their timeouts from it.
func Budget(req Request) time.Duration {
	_, modes, dur, err := parseRequest(req)
	if err != nil {
		return phaseTimeout
	}
	return time.Duration(len(modes)) * (4*phaseTimeout + dur)
}

// Run measures every requested path, one after another so a download on
// one path does not compete with the other. A path's failure is reported in
// its PathResult; the error is only for an invalid request.
func Run(ctx context.Context, req Request, d Dialers) (Result, error) {
	t, modes, dur, err := parseRequest(req)
	if err != nil {
		return Result{}, err
	}
	res := Result{
		Target: req.Target,
		Host:   t.host,
		Port:   t.port,
		URL:    t.url,
		TLS:    t.tls,
		Probe:  "banner",
	}
	if t.http {
		res.Probe = "http"
	}
	if t.url != "" {
		res.DurationMs = dur.Milliseconds()
	}
	for _, m := range modes {
		res.Paths = append(res.Paths, measure(ctx, t, m, d, dur))
	}
	res.Verdict = verdict(res.Paths)
	return res, nil
}

func msPtr(d time.Duration) *float64 {
	v := math.Round(float64(d)/float64(time.Millisecond)*10) / 10
	return &v
}

func pickIP(ips []net.IP) net.IP {
	for _, ip := range ips {
		if ip.To4() != nil {
			return ip
		}
	}
	return ips[0]
}

// phaseDeadline is now+phaseTimeout, but never past ctx's deadline.
func phaseDeadline(ctx context.Context, d time.Duration) time.Time {
	dl := time.Now().Add(d)
	if cd, ok := ctx.Deadline(); ok && cd.Before(dl) {
		return cd
	}
	return dl
}

func measure(ctx context.Context, t target, mode string, d Dialers, dur time.Duration) (r PathResult) {
	r.Mode = mode
	start := time.Now()
	fail := func(stage string, err error) PathResult {
		var re *mux.RemoteError
		if mode == ModeTunnel && errors.As(err, &re) {
			// The server could not reach the destination; whatever phase
			// noticed it, it is a connect failure on the far side.
			stage = "connect"
			r.Error = "tunnel server: " + re.Msg
		} else {
			if ctx.Err() != nil && !isTimeout(err) {
				err = fmt.Errorf("%v (%v)", err, ctx.Err())
			}
			r.Error = err.Error()
		}
		r.ErrorStage = stage
		r.OK = false
		return r
	}

	var conn net.Conn
	switch mode {
	case ModeDirect:
		ip := t.ip
		if ip == nil {
			resolve := d.Resolve
			if resolve == nil {
				resolve = func(ctx context.Context, host string) ([]net.IP, error) {
					return net.DefaultResolver.LookupIP(ctx, "ip", host)
				}
			}
			rctx, cancel := context.WithDeadline(ctx, phaseDeadline(ctx, phaseTimeout))
			t0 := time.Now()
			ips, err := resolve(rctx, t.host)
			cancel()
			r.DNSMs = msPtr(time.Since(t0))
			if err == nil && len(ips) == 0 {
				err = fmt.Errorf("no addresses for %s", t.host)
			}
			if err != nil {
				return fail("dns", err)
			}
			ip = pickIP(ips)
		}
		r.RemoteAddr = net.JoinHostPort(ip.String(), strconv.Itoa(t.port))
		if d.Direct == nil {
			return fail("connect", errors.New("direct dialer unavailable"))
		}
		cctx, cancel := context.WithDeadline(ctx, phaseDeadline(ctx, phaseTimeout))
		t0 := time.Now()
		c, err := d.Direct(cctx, r.RemoteAddr)
		cancel()
		if err != nil {
			return fail("connect", err)
		}
		r.ConnectMs = msPtr(time.Since(t0))
		conn = c
	case ModeTunnel:
		if d.Tunnel == nil {
			return fail("connect", errors.New("tunnel not connected"))
		}
		c, err := d.Tunnel(ctx, t.host, t.port)
		if err != nil {
			return fail("connect", err)
		}
		r.Notes = append(r.Notes, "tunnel connect is not acknowledged by the mux protocol; it is folded into tlsMs / firstByteMs")
		conn = c
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var c net.Conn = conn
	if t.tls {
		cfg := &tls.Config{
			InsecureSkipVerify: true, // timing, not trust; verified below
			VerifyConnection: func(cs tls.ConnectionState) error {
				if err := verifyCert(cs, t.host); err != nil {
					r.CertError = err.Error()
				}
				return nil
			},
		}
		if t.ip == nil {
			cfg.ServerName = t.host
		}
		if t.http {
			cfg.NextProtos = []string{"http/1.1"}
		}
		conn.SetDeadline(phaseDeadline(ctx, phaseTimeout))
		tc := tls.Client(conn, cfg)
		t0 := time.Now()
		if err := tc.Handshake(); err != nil {
			return fail("tls", err)
		}
		r.TLSMs = msPtr(time.Since(t0))
		c = tc
	}

	fb := &firstByteReader{r: c}
	if !t.http {
		c.SetDeadline(phaseDeadline(ctx, bannerWait))
		var b [1]byte
		_, err := fb.Read(b[:])
		switch {
		case err == nil:
			r.FirstByteMs = msPtr(fb.at.Sub(start))
		case isTimeout(err) && ctx.Err() == nil:
			r.Notes = append(r.Notes, fmt.Sprintf("server sent nothing within %s (the client may be expected to speak first); no first-byte time", bannerWait))
		default:
			return fail("response", err)
		}
		r.OK = true
		return r
	}

	c.SetDeadline(phaseDeadline(ctx, phaseTimeout))
	reqText := "GET " + t.path + " HTTP/1.1\r\nHost: " + t.hostHeader +
		"\r\nUser-Agent: netferry-speedtest\r\nAccept: */*\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(c, reqText); err != nil {
		return fail("request", err)
	}
	resp, err := http.ReadResponse(bufio.NewReaderSize(fb, 64<<10), nil)
	if err != nil {
		return fail("response", err)
	}
	defer resp.Body.Close()
	r.FirstByteMs = msPtr(fb.at.Sub(start))
	r.HTTPStatus = resp.StatusCode
	if t.url == "" {
		r.OK = true
		return r
	}

	dlStart := time.Now()
	c.SetDeadline(phaseDeadline(ctx, dur))
	buf := make([]byte, 64<<10)
	var dlErr error
	for {
		n, err := resp.Body.Read(buf)
		r.DownloadBytes += int64(n)
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			r.DownloadComplete = true
		} else if !isTimeout(err) || ctx.Err() != nil {
			dlErr = err
		}
		break
	}
	el := time.Since(dlStart)
	r.DownloadMs = msPtr(el)
	if el > 0 {
		r.DownloadBytesPerSec = int64(float64(r.DownloadBytes) / el.Seconds())
	}
	if dlErr != nil {
		return fail("download", dlErr)
	}
	r.OK = true
	return r
}

func verifyCert(cs tls.ConnectionState, host string) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("no certificate")
	}
	opts := x509.VerifyOptions{DNSName: host, Intermediates: x509.NewCertPool()}
	for _, c := range cs.PeerCertificates[1:] {
		opts.Intermediates.AddCert(c)
	}
	_, err := cs.PeerCertificates[0].Verify(opts)
	return err
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// firstByteReader records when the first byte arrives.
type firstByteReader struct {
	r  io.Reader
	at time.Time
}

func (f *firstByteReader) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if n > 0 && f.at.IsZero() {
		f.at = time.Now()
	}
	return n, err
}

// similarRatio: paths within this factor are reported as "similar".
const similarRatio = 1.2

func verdict(paths []PathResult) Verdict {
	var direct, tunnel *PathResult
	for i := range paths {
		switch paths[i].Mode {
		case ModeDirect:
			direct = &paths[i]
		case ModeTunnel:
			tunnel = &paths[i]
		}
	}
	if direct == nil || tunnel == nil {
		return Verdict{Summary: "only one path measured; nothing to compare"}
	}
	switch {
	case !direct.OK && !tunnel.OK:
		return Verdict{Summary: "both paths failed"}
	case !direct.OK:
		return Verdict{Faster: ModeTunnel, Summary: "direct failed (" + direct.ErrorStage + "); only the tunnel works"}
	case !tunnel.OK:
		return Verdict{Faster: ModeDirect, Summary: "tunnel failed (" + tunnel.ErrorStage + "); only direct works"}
	}

	var basis string
	var dv, tv float64
	higherBetter := false
	switch {
	case direct.DownloadBytesPerSec > 0 && tunnel.DownloadBytesPerSec > 0:
		basis, dv, tv, higherBetter = "download", float64(direct.DownloadBytesPerSec), float64(tunnel.DownloadBytesPerSec), true
	case direct.FirstByteMs != nil && tunnel.FirstByteMs != nil && *direct.FirstByteMs > 0 && *tunnel.FirstByteMs > 0:
		basis, dv, tv = "firstByte", *direct.FirstByteMs, *tunnel.FirstByteMs
	default:
		return Verdict{Summary: "both paths work, but no comparable metric was measured"}
	}

	winner, fast, slow := ModeDirect, dv, tv
	if (higherBetter && tv > dv) || (!higherBetter && tv < dv) {
		winner, fast, slow = ModeTunnel, tv, dv
	}
	ratio := slow / fast
	if higherBetter {
		ratio = fast / slow
	}
	ratio = math.Round(ratio*100) / 100
	describe := func(v float64) string {
		if higherBetter {
			return FormatRate(int64(v))
		}
		if v < 10 {
			return fmt.Sprintf("%.1fms", v)
		}
		return fmt.Sprintf("%.0fms", v)
	}
	label := "first byte"
	if higherBetter {
		label = "download"
	}
	v := Verdict{Basis: basis, Ratio: ratio}
	if ratio < similarRatio {
		v.Faster = "similar"
		v.Summary = fmt.Sprintf("similar: %s direct %s vs tunnel %s", label, describe(dv), describe(tv))
	} else {
		v.Faster = winner
		v.Summary = fmt.Sprintf("%s is %.1fx faster: %s direct %s vs tunnel %s", winner, ratio, label, describe(dv), describe(tv))
	}
	return v
}

// FormatRate renders bytes/second as Mbit/s, the unit people compare links
// in.
func FormatRate(bps int64) string {
	return fmt.Sprintf("%.2fMbps", float64(bps)*8/1e6)
}
