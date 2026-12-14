package netmon

import (
	"fmt"
	"log"
	"net"
	"syscall"
	"time"
)

// Watch opens a BSD routing socket (AF_ROUTE) and blocks until a network
// change is detected (interface up/down, address add/remove, route change).
// Returns nil on the first relevant change, or an error if the socket fails.
//
// Typical usage:
//
//	go func() { netChangeCh <- netmon.Watch(done, firstHopIP) }()
func Watch(done <-chan struct{}, firstHop net.IP) error {
	fd, err := syscall.Socket(syscall.AF_ROUTE, syscall.SOCK_RAW, 0)
	if err != nil {
		return fmt.Errorf("netmon: open routing socket: %w", err)
	}
	defer syscall.Close(fd)

	// Skip network events during the first few seconds after startup to
	// avoid reacting to route changes caused by our own firewall setup.
	startup := time.Now()

	// Fingerprint of the network we started on. A relevant routing event only
	// warrants a reconnect if the *settled* network differs from this — which
	// filters out macOS Wi-Fi power-save flaps on screen lock (the radio drops
	// and re-adds the same address on the same network).
	sample := fingerprintSampler(firstHop)
	baseline := sample()

	buf := make([]byte, 4096)
	for {
		// Check if we should stop before blocking on read.
		select {
		case <-done:
			return nil
		default:
		}

		// Set a read timeout so we can periodically check the done channel.
		tv := syscall.Timeval{Sec: 2}
		if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv); err != nil {
			return fmt.Errorf("netmon: set timeout: %w", err)
		}

		n, err := syscall.Read(fd, buf)
		if err != nil {
			// Timeout (EAGAIN/EWOULDBLOCK) or signal interruption (EINTR) —
			// loop back and check done, then retry.
			if isRetryableRecvErr(err) {
				continue
			}
			return fmt.Errorf("netmon: read routing socket: %w", err)
		}
		if n < 4 {
			continue
		}

		// Ignore events during the grace period after startup.
		if time.Since(startup) < 5*time.Second {
			continue
		}

		// Parse the routing message type (offset 3 in the rt_msghdr).
		msgType := buf[3]
		if isRelevantChange(msgType) {
			// Wait until the network settles before judging. A screen-lock
			// Wi-Fi power-save flap removes the address for several seconds
			// and then restores it — that settles back to the baseline
			// fingerprint and is ignored. Only a *stable, different* network
			// (real switch) or a window-long outage triggers a reconnect.
			if waitForStableFingerprint(baseline, sample, time.Sleep, done) {
				log.Printf("netmon: network changed (type=%d) %q -> %q, signalling reconnect", msgType, baseline, sample())
				return nil
			}
			log.Printf("netmon: transient network flap (type=%d), same network — ignoring", msgType)
		}
	}
}

// isRelevantChange returns true for routing message types that indicate
// a meaningful network topology change.
//
// RTM_ADD / RTM_DELETE / RTM_CHANGE are intentionally excluded: they fire
// on routine route-table updates (ARP, tunnel's own firewall rules, etc.)
// and would cause false-positive reconnects. We only care about interface
// state changes and address add/remove, which reliably indicate a real
// network switch (WiFi change, cable unplug, VPN up/down).
func isRelevantChange(msgType byte) bool {
	const (
		RTM_NEWADDR = 0xc
		RTM_DELADDR = 0xd
		RTM_IFINFO  = 0xe
		RTM_IFINFO2 = 0x12
	)
	switch msgType {
	case RTM_NEWADDR, RTM_DELADDR,
		RTM_IFINFO, RTM_IFINFO2:
		return true
	}
	return false
}
