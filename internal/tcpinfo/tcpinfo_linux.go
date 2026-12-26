//go:build linux

package tcpinfo

import (
	"net"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Read returns the connection's current statistics.
func Read(conn *net.TCPConn) (Sample, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return Sample{}, err
	}
	var info *unix.TCPInfo
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		info, sockErr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	}); err != nil {
		return Sample{}, err
	}
	if sockErr != nil {
		return Sample{}, sockErr
	}
	return Sample{
		RTT:          time.Duration(info.Rtt) * time.Microsecond,
		RTTVar:       time.Duration(info.Rttvar) * time.Microsecond,
		MinRTT:       minRTT(info.Min_rtt),
		DeliveryRate: info.Delivery_rate,
		AppLimited:   appLimited(info),
		BytesAcked:   info.Bytes_acked,
		BytesSent:    info.Bytes_sent,
		NotSent:      info.Notsent_bytes,
		Unacked:      info.Unacked,
		Cwnd:         info.Snd_cwnd,
		Retrans:      info.Total_retrans,
		Delivered:    info.Delivered,
	}, nil
}

// The kernel reports "no minimum yet" as all ones.
func minRTT(us uint32) time.Duration {
	if us == ^uint32(0) {
		return 0
	}
	return time.Duration(us) * time.Microsecond
}

// appLimited reads tcpi_delivery_rate_app_limited. It is a one-bit field in
// the eighth byte of struct tcp_info, which the Go struct leaves as unnamed
// padding; C bit-fields on Linux fill each byte from its lowest bit.
func appLimited(info *unix.TCPInfo) bool {
	return (*[8]byte)(unsafe.Pointer(info))[7]&1 != 0
}
