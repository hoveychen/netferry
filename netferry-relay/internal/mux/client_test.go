package mux

import (
	"net"
	"testing"
	"time"
)

// recordingCloser records whether Close was called.
type recordingCloser struct{ closed chan struct{} }

func (r *recordingCloser) Close() error {
	close(r.closed)
	return nil
}

// TestMuxClientClosesCtrlCloserOnRun verifies the split-mode ctrl SSH
// connection is closed when the client's Run() returns (member death /
// reconnect / teardown), preventing a ctrl connection leak.  Before the fix,
// Run's teardown closes only the FairWriter and ignores the ctrl connection.
func TestMuxClientClosesCtrlCloserOnRun(t *testing.T) {
	cli, srv := net.Pipe()
	mc := NewMuxClient(cli, cli)
	rc := &recordingCloser{closed: make(chan struct{})}
	mc.SetCtrlCloser(rc)

	done := make(chan struct{})
	go func() { _ = mc.Run(); close(done) }()

	// Kill the underlying transport → smux AcceptStream errors → Run returns.
	srv.Close()
	cli.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after transport closed")
	}
	select {
	case <-rc.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("ctrlCloser was not closed after Run returned (ctrl connection leak)")
	}
}

// TestMuxClientClosesConnCloserOnRun verifies the data-side (main) SSH
// connection is closed when the client's Run() returns.  Without this, every
// pool-member reconnect leaks the old data connection, its fd, and its SSH
// keepalive goroutine (the keepalive only exits when its SSH SendRequest
// errors, which never happens while the data connection is still half-alive).
func TestMuxClientClosesConnCloserOnRun(t *testing.T) {
	cli, srv := net.Pipe()
	mc := NewMuxClient(cli, cli)
	rc := &recordingCloser{closed: make(chan struct{})}
	mc.SetConnCloser(rc)

	done := make(chan struct{})
	go func() { _ = mc.Run(); close(done) }()

	// Kill the underlying transport → smux AcceptStream errors → Run returns.
	srv.Close()
	cli.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after transport closed")
	}
	select {
	case <-rc.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connCloser was not closed after Run returned (data connection leak)")
	}
}

// blockingCloser's Close blocks until release is closed, like ssh.Client.Close
// on a jump-host channel whose underlying TCP send buffer is stuck.
type blockingCloser struct {
	entered chan struct{}
	release chan struct{}
}

func (b *blockingCloser) Close() error {
	close(b.entered)
	<-b.release
	return nil
}

// TestMuxClientRunReturnsWhenCloserBlocks reproduces the field "black hole"
// pool member: its smux session had died, but Run was stuck closing the SSH
// connection over a stalled jump channel, so done was never set, the member
// was never reconnected, and the pool kept routing streams to it (each failing
// instantly with "io: read/write on closed pipe") until the user restarted the
// whole tunnel.
func TestMuxClientRunReturnsWhenCloserBlocks(t *testing.T) {
	cli, srv := net.Pipe()
	mc := NewMuxClient(cli, cli)
	bc := &blockingCloser{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(bc.release)
	mc.SetConnCloser(bc)

	done := make(chan struct{})
	go func() { _ = mc.Run(); close(done) }()

	srv.Close()
	cli.Close()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return while the conn closer was blocked (member never reconnects)")
	}
	if !mc.IsClosed() {
		t.Fatal("IsClosed() = false after Run returned")
	}
	select {
	case <-bc.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("connCloser was never called")
	}
}

// TestMuxClientIsClosedFollowsSession verifies a client whose smux session has
// closed reports IsClosed even before Run has finished tearing down, so the
// pool stops picking it. A closed session reports NumStreams()==0, which made
// the dead member the "least loaded" pick for every DNS query.
func TestMuxClientIsClosedFollowsSession(t *testing.T) {
	cli, srv := net.Pipe()
	defer srv.Close()
	mc := NewMuxClient(cli, cli)
	mc.session.Close()
	if !mc.IsClosed() {
		t.Fatal("IsClosed() = false for a client whose smux session is closed")
	}
}
