package main

import (
	"context"
	"net"
	"time"

	"github.com/hoveychen/netferry/relay/internal/mux"
	"github.com/hoveychen/netferry/relay/internal/sockmark"
	"github.com/hoveychen/netferry/relay/internal/speedtest"
	"github.com/hoveychen/netferry/relay/internal/stats"
)

// speedTestDialers wires the speedtest to this process's two real paths.
// Neither path calls Counters.ConnOpen, so test connections stay out of the
// connection history (/connections, conns.jsonl) and the destinations view;
// tunnel bytes still count toward the global throughput totals.
func speedTestDialers(client mux.TunnelClient) speedtest.Dialers {
	return speedtest.Dialers{
		// Direct: the same firewall-exempt dialer as "direct" route rules.
		Direct: func(ctx context.Context, addr string) (net.Conn, error) {
			timeout := 10 * time.Second
			if dl, ok := ctx.Deadline(); ok {
				timeout = time.Until(dl)
			}
			return sockmark.DialTimeout("tcp", addr, timeout)
		},
		// Tunnel: a mux channel like any proxied connection; a host name is
		// resolved by the server, as for real tunnel traffic.
		Tunnel: func(_ context.Context, host string, port int) (net.Conn, error) {
			family := 2 // AF_INET; also used for names
			if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
				family = 10
			}
			c, err := client.OpenTCP(family, host, port, stats.DefaultPriority)
			if err != nil {
				return nil, err
			}
			return c, nil
		},
	}
}
