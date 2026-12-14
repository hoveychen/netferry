//go:build !darwin && !linux

package netmon

import "net"

// Watch is a no-op on unsupported platforms. It blocks until done is closed.
func Watch(done <-chan struct{}, _ net.IP) error {
	<-done
	return nil
}
