// Package sockmark tags the tunnel's own outbound sockets so the firewall
// rules can let them through instead of redirecting them back into the local
// proxy.
//
// On Linux the tag is SO_MARK. Matching on the socket mark (rather than on the
// owning uid) keeps the exemption scoped to netferry itself: a user who runs
// everything as root still has their traffic proxied.
//
// On Windows the WinDivert method runs inside this process and has no socket
// mark to match, so direct dials bind a local port registered here before the
// SYN leaves; the divert loop passes packets from registered ports through
// (see IsBypassTCPPort).
//
// macOS needs neither: the pf rules exempt the tunnel's own (root) process.
package sockmark

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Bypass is the SO_MARK value set on the tunnel's direct-dial sockets. The
// firewall returns early for packets carrying it. It must differ from the
// TPROXY fwmark (default 1).
const Bypass = 0x4e46 // "NF"

// ListenUDP is net.ListenUDP("udp", nil) with the bypass mark applied.
func ListenUDP() (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: control}
	pc, err := lc.ListenPacket(context.Background(), "udp", ":0")
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

// ── Bypass port registry (used by the Windows divert loop) ──────────────────

var bypassTCP struct {
	held  atomic.Int32 // total holds; lets the per-packet check skip the lock
	mu    sync.Mutex
	ports map[uint16]int
}

// releaseDelay keeps a port registered for a while after its connection is
// closed so the trailing FIN/ACK packets are not diverted into the proxy. A
// variable so tests can shorten it.
var releaseDelay = 30 * time.Second

func holdTCPPort(p uint16) {
	bypassTCP.mu.Lock()
	if bypassTCP.ports == nil {
		bypassTCP.ports = make(map[uint16]int)
	}
	bypassTCP.ports[p]++
	bypassTCP.mu.Unlock()
	bypassTCP.held.Add(1)
}

func releaseTCPPort(p uint16) {
	bypassTCP.mu.Lock()
	if bypassTCP.ports[p] > 0 {
		bypassTCP.ports[p]--
		if bypassTCP.ports[p] == 0 {
			delete(bypassTCP.ports, p)
		}
		bypassTCP.held.Add(-1)
	}
	bypassTCP.mu.Unlock()
}

func releaseTCPPortLater(p uint16) {
	if releaseDelay <= 0 {
		releaseTCPPort(p)
		return
	}
	time.AfterFunc(releaseDelay, func() { releaseTCPPort(p) })
}

// IsBypassTCPPort reports whether TCP packets from local port p belong to one
// of the tunnel's own direct dials and must not be redirected into the proxy.
func IsBypassTCPPort(p uint16) bool {
	if bypassTCP.held.Load() == 0 {
		return false
	}
	bypassTCP.mu.Lock()
	defer bypassTCP.mu.Unlock()
	return bypassTCP.ports[p] > 0
}

// bypassConn releases its registered local port (after releaseDelay) on Close.
type bypassConn struct {
	*net.TCPConn
	port uint16
	once sync.Once
}

func (c *bypassConn) Close() error {
	err := c.TCPConn.Close()
	c.once.Do(func() { releaseTCPPortLater(c.port) })
	return err
}

// dialRegistered dials addr from a local port that is registered as a bypass
// port before the SYN is sent. Go gives no hook between bind and connect, so
// the port is picked up front: a throwaway listener reserves an ephemeral
// port, it is closed, registered, and the dial binds it explicitly. Another
// process grabbing the port in that microsecond window surfaces as
// "address in use" and is retried with a fresh port.
func dialRegistered(network, addr string, timeout time.Duration) (net.Conn, error) {
	raddr, err := net.ResolveTCPAddr(network, addr)
	if err != nil {
		return nil, err
	}
	fam, wildcard := "tcp4", "0.0.0.0:0"
	if raddr.IP != nil && raddr.IP.To4() == nil {
		fam, wildcard = "tcp6", "[::]:0"
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		ln, err := net.Listen(fam, wildcard)
		if err != nil {
			return nil, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		ln.Close()

		holdTCPPort(uint16(port))
		d := net.Dialer{Deadline: deadline, LocalAddr: &net.TCPAddr{Port: port}}
		c, err := d.Dial(fam, raddr.String())
		if err == nil {
			return &bypassConn{TCPConn: c.(*net.TCPConn), port: uint16(port)}, nil
		}
		if isAddrInUse(err) {
			releaseTCPPort(uint16(port)) // nothing was sent from it
			lastErr = err
			continue
		}
		releaseTCPPortLater(uint16(port)) // a SYN may still be in flight
		return nil, err
	}
	return nil, lastErr
}

const wsaeaddrinuse = syscall.Errno(10048) // WSAEADDRINUSE

func isAddrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, wsaeaddrinuse)
}
