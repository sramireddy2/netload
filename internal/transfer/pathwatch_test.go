package transfer

import (
	"testing"
	"time"

	"netload/internal/probe"
	"netload/internal/tcpinfo"
)

// pathScript drives a pathWatch through a connection's life in 20 ms steps.
type pathScript struct {
	w     pathWatch
	now   time.Duration
	acked uint64
}

const pathTick = 20 * time.Millisecond

// run advances to `until`. delivering: acknowledgements arrive. inFlight and
// retrans are the connection's counters; answered: each step's probe (sent
// that step) is answered. It reports whether a replacement was asked for.
func (p *pathScript) run(until time.Duration, delivering bool, inFlight, retrans uint32, answered bool) bool {
	asked := false
	for ; p.now < until; p.now += pathTick {
		if delivering {
			p.acked += 50_000
		}
		p.w.onSample(p.now, tcpinfo.Sample{BytesAcked: p.acked, Unacked: inFlight, Retrans: retrans})
		r := probe.Result{Sent: p.now, At: p.now + time.Millisecond, RTT: time.Millisecond, Lost: !answered}
		if p.w.onProbe(r) {
			asked = true
		}
	}
	return asked
}

func TestPathWatchReplacesAStuckConnectionWhenProbesReturn(t *testing.T) {
	var p pathScript
	if p.run(10*time.Second, true, 40, 0, true) {
		t.Fatal("asked to replace a connection that was delivering")
	}
	// The path goes silent: nothing acknowledged, the kernel retransmits,
	// probes go unanswered. Nothing to act on.
	if p.run(20*time.Second, false, 40, 4, false) {
		t.Fatal("asked to replace during the silence: no sign the path is back")
	}
	// Probes are answered again and the connection is still stuck.
	before := p.now
	if !p.run(21*time.Second, false, 40, 5, true) {
		t.Fatal("the path came back and the stuck connection was not replaced")
	}
	// Asked once, after a handful of replies, not at the first.
	var q pathScript
	q.run(10*time.Second, true, 40, 0, true)
	q.run(20*time.Second, false, 40, 4, false)
	if q.run(before+time.Duration(pathBackReplies-1)*pathTick, false, 40, 5, true) {
		t.Fatalf("asked after fewer than %d replies", pathBackReplies)
	}
	if !q.run(before+time.Duration(pathBackReplies)*pathTick, false, 40, 5, true) {
		t.Fatalf("not asked after %d replies", pathBackReplies)
	}
	if q.run(before+2*time.Second, false, 40, 5, true) {
		t.Fatal("asked twice for the same connection")
	}
}

func TestPathWatchLeavesOtherStallsAlone(t *testing.T) {
	for _, tc := range []struct {
		name              string
		stall             time.Duration
		inFlight, retrans uint32
	}{
		// The receiver stopped reading (a slow disk): its kernel still
		// acknowledges, so nothing is in flight and nothing is retransmitted.
		{"receiver not reading", 20 * time.Second, 0, 0},
		// In flight but never retransmitted: the kernel does not think the
		// packets are lost.
		{"no retransmission", 20 * time.Second, 40, 0},
		// A hiccup shorter than the limit, retransmissions and all.
		{"short", silenceAfter - 2*pathTick, 40, 3},
	} {
		var p pathScript
		p.run(5*time.Second, true, 40, 0, true)
		if p.run(5*time.Second+tc.stall, false, tc.inFlight, tc.retrans, true) {
			t.Errorf("%s: asked to replace the connection", tc.name)
		}
	}

	// The connection recovers by itself just as the probes return: replies
	// to probes sent before it was stuck do not count, and progress clears
	// everything.
	var p pathScript
	p.run(5*time.Second, true, 40, 0, true)
	p.run(15*time.Second, false, 40, 4, false)
	p.w.onProbe(probe.Result{Sent: time.Second, At: p.now}) // a very late reply
	for i := 0; i < pathBackReplies-1; i++ {
		p.w.onProbe(probe.Result{Sent: p.now, At: p.now})
	}
	if p.run(20*time.Second, true, 40, 4, true) {
		t.Error("asked to replace a connection that had recovered")
	}
}
