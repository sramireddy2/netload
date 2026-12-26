// Package tcpinfo reads the kernel's statistics for a TCP connection
// (TCP_INFO on Linux).
//
// These numbers are free: the kernel keeps them for every connection anyway.
// The round-trip time is the kernel's smoothed value, a running average that
// moves one eighth of the way to each new measurement, so it lags a sudden
// change by a few acknowledgements. There is no way to read individual
// measurements without tracing the kernel.
package tcpinfo

import (
	"errors"
	"time"
)

// ErrUnsupported is returned on systems without TCP_INFO.
var ErrUnsupported = errors.New("tcpinfo: not supported on this system")

// Sample is one reading of a connection's statistics.
type Sample struct {
	// RTT is the smoothed round-trip time; zero before the first measurement.
	RTT    time.Duration
	RTTVar time.Duration
	// MinRTT is the kernel's own windowed minimum (five minutes by default).
	MinRTT time.Duration
	// DeliveryRate is the most recent rate at which data reached the
	// receiver, in bytes per second.
	DeliveryRate uint64
	// AppLimited reports that the delivery rate was held down by the sender
	// having nothing to send, not by the path.
	AppLimited bool
	BytesAcked uint64
	BytesSent  uint64
	// NotSent is how many bytes the application has written that the kernel
	// has not sent yet.
	NotSent uint32
	// Unacked is the number of packets in flight.
	Unacked uint32
	// Cwnd is the congestion window in packets.
	Cwnd uint32
	// Retrans counts packets retransmitted over the connection's life.
	Retrans uint32
	// Delivered counts packets acknowledged over the connection's life. If it
	// has not moved since the previous reading, nothing was acknowledged in
	// between and RTT is unchanged.
	Delivered uint32
}
