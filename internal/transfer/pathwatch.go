package transfer

import (
	"time"

	"netload/internal/probe"
	"netload/internal/tcpinfo"
)

// A connection whose path went silent does not notice the moment the path
// returns. TCP tries again on a timer that doubles after every failure, so
// after a silence of n seconds the connection can sit idle for up to another
// n (measured on the test bench: a path silent for 10 s was used again 4.7
// to 5.8 s after it came back). The echo probes do notice: they are sent
// fifty times a second whatever happened to the ones before.
//
// So when the data connection is stuck and probes are being answered again,
// the connection is replaced. A new one starts at once and continues from
// what the receiver holds.

// pathBackReplies is how many answered probes it takes to say the path is
// back: a tenth of a second of a working path, both ways.
const pathBackReplies = 5

// pathWatch decides when a connection should be replaced because the path
// has come back and the connection has not noticed.
type pathWatch struct {
	seen bool
	// The last moment the connection was making progress (something was
	// acknowledged, or nothing was in flight), and the retransmission count
	// then.
	acked      uint64
	progressAt time.Duration
	retrans    uint32
	// stuck: packets are in flight, nothing has been acknowledged for
	// silenceAfter, and the kernel has timed out and sent again at least
	// once. (A receiver that has merely stopped reading is not this: its
	// kernel still acknowledges, and nothing is retransmitted.)
	stuck   bool
	stuckAt time.Duration
	// replies counts answers to probes sent after the connection was stuck.
	replies int
}

// onSample takes a reading of the data connection.
func (w *pathWatch) onSample(now time.Duration, s tcpinfo.Sample) {
	if !w.seen || s.BytesAcked != w.acked || s.Unacked == 0 {
		w.seen, w.acked, w.progressAt, w.retrans = true, s.BytesAcked, now, s.Retrans
		w.stuck, w.replies = false, 0
		return
	}
	if !w.stuck && now-w.progressAt >= silenceAfter && s.Retrans > w.retrans {
		w.stuck, w.stuckAt, w.replies = true, now, 0
	}
}

// onProbe takes a probe's outcome and reports whether the connection should
// be replaced now. It says so once.
func (w *pathWatch) onProbe(r probe.Result) bool {
	if r.Lost || !w.stuck || r.Sent < w.stuckAt {
		return false
	}
	w.replies++
	if w.replies < pathBackReplies {
		return false
	}
	w.stuck, w.replies = false, 0
	// Not again on this connection unless it makes progress first.
	w.progressAt = r.At
	return true
}
