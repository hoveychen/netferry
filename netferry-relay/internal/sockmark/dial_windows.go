//go:build windows

package sockmark

import (
	"net"
	"time"
)

// DialTimeout dials from a local port registered with IsBypassTCPPort so the
// in-process WinDivert loop passes the connection through instead of
// redirecting it back into the proxy.
func DialTimeout(network, addr string, timeout time.Duration) (net.Conn, error) {
	return dialRegistered(network, addr, timeout)
}
