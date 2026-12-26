//go:build !linux

package tcpinfo

import "net"

// Read is unavailable off Linux.
func Read(conn *net.TCPConn) (Sample, error) {
	return Sample{}, ErrUnsupported
}
