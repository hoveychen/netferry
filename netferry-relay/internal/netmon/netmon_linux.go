package netmon

import (
	"fmt"
	"log"
	"net"
	"syscall"
	"time"
	"unsafe"
)

// Watch opens a netlink routing socket and blocks until a network change is
// detected (interface up/down, address add/remove, route change).
// Returns nil on the first relevant change, or an error if the socket fails.
func Watch(done <-chan struct{}, firstHop net.IP) error {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW, syscall.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("netmon: open netlink socket: %w", err)
	}
	defer syscall.Close(fd)

	// Subscribe to link and address change groups only.
	// Route groups (RTNLGRP_IPV4_ROUTE, RTNLGRP_IPV6_ROUTE) are excluded
	// because they fire on routine route-table updates (nft/iptables rules,
	// tunnel's own setup) and cause false-positive reconnects.
	addr := &syscall.SockaddrNetlink{
		Family: syscall.AF_NETLINK,
		Groups: (1 << (syscall.RTNLGRP_LINK - 1)) |
			(1 << (syscall.RTNLGRP_IPV4_IFADDR - 1)) |
			(1 << (syscall.RTNLGRP_IPV6_IFADDR - 1)),
	}
	if err := syscall.Bind(fd, addr); err != nil {
		return fmt.Errorf("netmon: bind netlink: %w", err)
	}

	// Skip network events during the first few seconds after startup to
	// avoid reacting to route changes caused by our own firewall setup.
	startup := time.Now()

	// Fingerprint of the network we started on. A relevant event only warrants
	// a reconnect if the *settled* network differs from this — filtering out
	// transient interface/address flaps on the same network.
	sample := fingerprintSampler(firstHop)
	baseline := sample()

	buf := make([]byte, 4096)
	for {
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

		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			if isRetryableRecvErr(err) {
				continue
			}
			return fmt.Errorf("netmon: read netlink: %w", err)
		}
		if n < syscall.SizeofNlMsghdr {
			continue
		}

		// Ignore events during the grace period after startup.
		if time.Since(startup) < 5*time.Second {
			continue
		}

		// Parse netlink message header.
		hdr := (*syscall.NlMsghdr)(unsafe.Pointer(&buf[0]))
		if isRelevantChange(hdr.Type) {
			// Wait until the network settles before judging. A transient flap
			// settles back to the baseline fingerprint and is ignored; only a
			// *stable, different* network (real switch) or a window-long
			// outage triggers a reconnect.
			if waitForStableFingerprint(baseline, sample, time.Sleep, done) {
				log.Printf("netmon: network changed (type=%d) %q -> %q, signalling reconnect", hdr.Type, baseline, sample())
				return nil
			}
			log.Printf("netmon: transient network flap (type=%d), same network — ignoring", hdr.Type)
		}
	}
}

func isRelevantChange(msgType uint16) bool {
	switch msgType {
	case syscall.RTM_NEWLINK, syscall.RTM_DELLINK,
		syscall.RTM_NEWADDR, syscall.RTM_DELADDR:
		return true
	}
	return false
}
