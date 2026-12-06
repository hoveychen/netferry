//go:build !windows

package sockmark

import (
	"net"
	"time"
)

// DialTimeout is net.DialTimeout with the bypass mark applied to the socket.
func DialTimeout(network, addr string, timeout time.Duration) (net.Conn, error) {
	d := &net.Dialer{Timeout: timeout, Control: control}
	return d.Dial(network, addr)
}
