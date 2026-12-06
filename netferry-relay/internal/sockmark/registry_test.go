package sockmark

import (
	"io"
	"net"
	"testing"
	"time"
)

// dialRegistered is the Windows DialTimeout; the logic is platform-neutral so
// it is exercised here on every OS.
func TestDialRegisteredHoldsPortUntilAfterClose(t *testing.T) {
	old := releaseDelay
	releaseDelay = 50 * time.Millisecond
	defer func() { releaseDelay = old }()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	c, err := dialRegistered("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dialRegistered: %v", err)
	}
	port := uint16(c.LocalAddr().(*net.TCPAddr).Port)
	if !IsBypassTCPPort(port) {
		t.Fatalf("local port %d not registered while the conn is open", port)
	}
	srv := <-accepted
	defer srv.Close()
	if got := uint16(srv.RemoteAddr().(*net.TCPAddr).Port); got != port {
		t.Fatalf("server saw source port %d, registered %d", got, port)
	}

	// Half-close must stay reachable through the wrapper (handleDirect uses it).
	cw, ok := c.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("conn does not expose CloseWrite")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if _, err := io.ReadAll(srv); err != nil {
		t.Fatalf("server read after half-close: %v", err)
	}

	c.Close()
	c.Close() // idempotent: must not release twice
	if !IsBypassTCPPort(port) {
		t.Fatal("port released immediately; trailing FIN/ACK would be diverted")
	}
	deadline := time.Now().Add(2 * time.Second)
	for IsBypassTCPPort(port) {
		if time.Now().After(deadline) {
			t.Fatal("port never released after Close")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := bypassTCP.held.Load(); n != 0 {
		t.Fatalf("held counter = %d after release, want 0", n)
	}
}

func TestDialRegisteredFailureReleases(t *testing.T) {
	old := releaseDelay
	releaseDelay = 0
	defer func() { releaseDelay = old }()

	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens: connection refused

	if _, err := dialRegistered("tcp", addr, time.Second); err == nil {
		t.Fatal("expected dial error")
	}
	if n := bypassTCP.held.Load(); n != 0 {
		t.Fatalf("held counter = %d after failed dial, want 0", n)
	}
}

func TestIsBypassTCPPortEmpty(t *testing.T) {
	if IsBypassTCPPort(443) {
		t.Fatal("unregistered port reported as bypass")
	}
}
