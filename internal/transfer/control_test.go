package transfer

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"netload/core"
	"netload/internal/probe"
	"netload/internal/tcpinfo"
	"netload/internal/telemetry"
)

const testMSS = 1448

func TestRateWindow(t *testing.T) {
	for _, tc := range []struct {
		bytesPerSec uint64
		want        time.Duration
	}{
		{2_500_000, 200 * time.Millisecond},  // 20 Mbit/s: 40 packets take 23 ms; the floor applies
		{125_000, 463360 * time.Microsecond}, // 1 Mbit/s: 40 packets
		{12_500, 2 * time.Second},            // 100 kbit/s: 40 packets take 4.6 s; the cap applies
		{0, 2 * time.Second},
	} {
		if got := rateWindow(testMSS, tc.bytesPerSec); got != tc.want {
			t.Errorf("rateWindow at %d bytes/s = %v, want %v", tc.bytesPerSec, got, tc.want)
		}
	}
}

// The numbers are the ones measured on the bench in M3: the data connection
// read 12.05 ms of added delay at 5% of the link with no queue at all.
func TestWithoutPacketGap(t *testing.T) {
	const slow = 119_500 // bytes/s: 0.96 Mbit/s, one packet every 12.1 ms
	if got := withoutPacketGap(12050*time.Microsecond, testMSS, slow); got != 0 {
		t.Errorf("phantom delay at a low rate: %v left, want 0", got)
	}
	// A real 40 ms queue on top of the gap survives the correction.
	got := withoutPacketGap(52*time.Millisecond, testMSS, slow)
	if got < 39*time.Millisecond || got > 41*time.Millisecond {
		t.Errorf("real queue at a low rate: %v left, want about 40ms", got)
	}
	// Near the link's speed the gap is small.
	got = withoutPacketGap(10*time.Millisecond, testMSS, 2_400_000)
	if got < 9300*time.Microsecond || got > 9500*time.Microsecond {
		t.Errorf("at 19 Mbit/s: %v left, want about 9.4ms", got)
	}
	if got := withoutPacketGap(time.Second, testMSS, 0); got != 0 {
		t.Errorf("unknown rate: %v, want 0", got)
	}
}

// newSteering returns steering around a real controller, recording every rate
// it applies.
func newSteering(t *testing.T, cfg core.ControlConfig) (*steering, *[]uint64) {
	t.Helper()
	ctl, err := core.NewController(cfg)
	if err != nil {
		t.Fatal(err)
	}
	applied := &[]uint64{}
	st := &steering{ctl: ctl, cfg: cfg, mss: testMSS, budget: DefaultBudget, rate: ctl.Rate(), peak: ctl.Rate(),
		setRate: func(bps uint64) error { *applied = append(*applied, bps); return nil }}
	t.Cleanup(func() { st.ctl.Close() }) // whichever controller it ends with
	return st, applied
}

func estimate(added time.Duration) core.DelayEstimate {
	return core.DelayEstimate{HasBaseline: true, HasCurrent: true,
		Baseline: 20 * time.Millisecond, Current: 20*time.Millisecond + added, Added: added}
}

// sending builds the connection's counters as if it had sent and had
// acknowledged at the given rates since time zero.
func sending(at time.Duration, sentPerSec, ackedPerSec float64, retrans uint32) tcpinfo.Sample {
	return tcpinfo.Sample{BytesSent: uint64(sentPerSec * at.Seconds()),
		BytesAcked: uint64(ackedPerSec * at.Seconds()), Retrans: retrans}
}

func TestSteeringMeasuresRates(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	for now := time.Duration(0); now <= 190*time.Millisecond; now += tick {
		st.remember(now, sending(now, 125_000, 100_000, 0))
	}
	if _, _, _, ok := st.rates(180*time.Millisecond, 200*time.Millisecond); ok {
		t.Fatal("rates reported before a full window of history exists")
	}
	for now := 200 * time.Millisecond; now <= time.Second; now += tick {
		st.remember(now, sending(now, 125_000, 100_000, 0))
	}
	sent, delivered, span, ok := st.rates(time.Second, 200*time.Millisecond)
	if !ok || span != 200*time.Millisecond || sent < 124_990 || sent > 125_010 ||
		delivered < 99_990 || delivered > 100_010 {
		t.Fatalf("rates = %d sent, %d delivered over %v (ok %v); want 125000, 100000 over 200ms",
			sent, delivered, span, ok)
	}

	// Old readings are dropped, but enough stay for the longest window.
	for now := time.Second + tick; now <= 10*time.Second; now += tick {
		st.remember(now, sending(now, 125_000, 100_000, 0))
	}
	if len(st.history) > int(counterHistory/tick)+2 {
		t.Fatalf("history holds %d readings; it should stay near %d", len(st.history), counterHistory/tick)
	}
	if _, _, span, ok := st.rates(10*time.Second, maxRateWindow); !ok || span != maxRateWindow {
		t.Fatalf("longest window: span %v, ok %v", span, ok)
	}
}

// The first acknowledgement takes a round trip to come back. A window that
// opens before it reads "delivered" low by that round trip, so no rates are
// reported until the window opens on a connection that is already delivering.
func TestSteeringRatesWaitForTheFirstAcknowledgement(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick, trip = 20 * time.Millisecond, 40 * time.Millisecond
	reading := func(now time.Duration) tcpinfo.Sample {
		s := tcpinfo.Sample{BytesSent: uint64(125_000 * now.Seconds())}
		if now > trip {
			s.BytesAcked = uint64(125_000 * (now - trip).Seconds())
		}
		return s
	}
	for now := time.Duration(0); now <= 240*time.Millisecond; now += tick {
		st.remember(now, reading(now))
	}
	// 200 ms of history exists, but it opens before anything was acknowledged.
	if _, _, _, ok := st.rates(240*time.Millisecond, 200*time.Millisecond); ok {
		t.Fatal("rates reported over a window that opens before the first acknowledgement")
	}
	for now := 260 * time.Millisecond; now <= 300*time.Millisecond; now += tick {
		st.remember(now, reading(now))
	}
	sent, delivered, _, ok := st.rates(300*time.Millisecond, 200*time.Millisecond)
	if !ok || delivered < 124_000 || delivered > 126_000 || sent < 124_000 || sent > 126_000 {
		t.Fatalf("rates = %d sent, %d delivered (ok %v); want both 125000", sent, delivered, ok)
	}
}

func TestSteeringPrefersProbesAndFallsBackToTCP(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	now := time.Duration(0)
	step := func(probing bool, tcpEst, probeEst core.DelayEstimate) (string, *int64) {
		rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, probing, tcpEst, probeEst)
		now += tick
		return rec.Signal, rec.AddedNs
	}

	// Probes available: they steer, whatever the data connection reads.
	if signal, added := step(true, estimate(12*time.Millisecond), estimate(time.Millisecond)); signal != "probe" || added == nil || *added != 1_000_000 {
		t.Fatalf("with probes: signal %q, added %v; want probe, 1 ms", signal, added)
	}
	// Probes have nothing to say right now: the data connection stands in,
	// with one packet gap (11.6 ms at 1 Mbit/s) taken off.
	signal, added := step(true, estimate(12*time.Millisecond), core.DelayEstimate{HasBaseline: true})
	if signal != "tcp" || added == nil || *added < 300_000 || *added > 500_000 {
		t.Fatalf("probes silent: signal %q, added %v; want tcp, about 416 us", signal, added)
	}
	// Probes switched off entirely.
	if signal, _ := step(false, estimate(12*time.Millisecond), estimate(0)); signal != "tcp" {
		t.Fatalf("no probes: signal %q, want tcp", signal)
	}
	// Nothing measured at all.
	if signal, added := step(true, core.DelayEstimate{}, core.DelayEstimate{}); signal != "" || added != nil {
		t.Fatalf("nothing measured: signal %q, added %v; want none", signal, added)
	}
	if got := st.summary().Signal; got != "probe+tcp" {
		t.Fatalf("summary signal %q, want probe+tcp", got)
	}
}

// At a low rate the uncorrected data-connection signal reads far over the
// threshold with no queue at all. Steering by it alone must still climb.
func TestSteeringByTCPDoesNotSpiralAtLowRates(t *testing.T) {
	st, applied := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	for now := time.Duration(0); now < 3*time.Second; now += tick {
		rate := float64(st.rate)
		gap := time.Duration(testMSS / rate * float64(time.Second))
		rec := st.tick(now, sending(now, rate, rate, 0), true, false, estimate(gap), core.DelayEstimate{})
		if rec.Event != "" {
			t.Fatalf("at %v: %s with no queue (rate %d bytes/s)", now, rec.Event, st.rate)
		}
	}
	if st.rate < 4*125_000 {
		t.Fatalf("after 3 s the rate is %d bytes/s; it should have doubled a few times from 125000", st.rate)
	}
	if len(*applied) == 0 || (*applied)[len(*applied)-1] != st.rate*8 {
		t.Fatalf("the pacer was not given the final rate")
	}
}

func TestSteeringCutsAndCounts(t *testing.T) {
	st, applied := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	now := time.Duration(0)
	// A fifth of what is sent is not getting through: a real overload, which
	// ends startup at the first cut.
	for ; now < time.Second; now += tick {
		st.tick(now, sending(now, 125_000, 100_000, 0), true, true, core.DelayEstimate{}, estimate(time.Millisecond))
	}
	before := st.rate
	rec := st.tick(now, sending(now, 125_000, 100_000, 0), true, true, core.DelayEstimate{}, estimate(30*time.Millisecond))
	if rec.Event != "cut_delay" || rec.State != "steady" || st.rate >= before {
		t.Fatalf("over the threshold: %+v, rate %d -> %d; want a cut", rec, before, st.rate)
	}
	sum := st.summary()
	if sum.Cuts != 1 || sum.LossCuts != 0 || sum.StartupSeconds < 0.9 || sum.StartupSeconds > 1.1 ||
		sum.PeakRateBps != before*8 || sum.FinalRateBps != st.rate*8 ||
		sum.ThresholdMs != 10 || sum.BudgetMs != 15 || sum.Signal != "probe" {
		t.Fatalf("summary %+v", sum)
	}
	if got := (*applied)[len(*applied)-1]; got != st.rate*8 {
		t.Fatalf("pacer given %d bit/s, want %d", got, st.rate*8)
	}
}

// A delay that appears and then sits still however often the rate is cut is
// the path getting longer: the estimators are told to start their baselines
// afresh, once, and it is not counted as a cut.
func TestSteeringRebasesWhenThePathGetsLonger(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{YieldWhenCrowded: true})
	st.yield = true
	var rebasedAt []uint64
	st.rebase = func(nowNs uint64) { rebasedAt = append(rebasedAt, nowNs) }
	const tick = 20 * time.Millisecond
	now := time.Duration(0)
	for ; now < 4*time.Second; now += tick {
		st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, estimate(time.Millisecond))
	}
	jump := now
	events := map[string]int{}
	for ; now < jump+5*time.Second; now += tick {
		added := 30 * time.Millisecond
		if len(rebasedAt) > 0 {
			added = time.Millisecond // the fresh baseline: nothing is being added
		}
		rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, estimate(added))
		events[rec.Event]++
	}
	if len(rebasedAt) != 1 || events["rebase"] != 1 {
		t.Fatalf("rebased %d times (events %v), want once", len(rebasedAt), events)
	}
	if at := time.Duration(rebasedAt[0]) - jump; at < 2900*time.Millisecond || at > 3600*time.Millisecond {
		t.Fatalf("rebased %v after the path changed, want about 3 s", at)
	}
	sum := st.summary()
	if sum.Rebases != 1 || sum.Cuts != events["cut_delay"] || sum.Cuts < 6 || sum.Crowded != "yield" || sum.HeldSeconds != 0 {
		t.Fatalf("summary %+v, events %v", sum, events)
	}
	if st.lastCut >= time.Duration(rebasedAt[0]) {
		t.Fatalf("the rebase was recorded as a cut (last cut at %v)", st.lastCut)
	}
}

// By default, a delay that stays high and keeps moving stops the cuts after
// three and the rate is held; the time spent holding is reported.
func TestSteeringHoldsWhenCrowded(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	now := time.Duration(0)
	for ; now < 4*time.Second; now += tick {
		st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, estimate(time.Millisecond))
	}
	var last string
	for from := now; now < from+10*time.Second; now += tick {
		saw := time.Duration(60+(now-from)/(200*time.Millisecond)%10*8) * time.Millisecond
		last = st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, estimate(saw)).State
	}
	sum := st.summary()
	if last != "holding" || sum.Cuts != 3 || sum.Rebases != 0 || sum.Crowded != "hold" ||
		sum.HeldSeconds < 8 || sum.HeldSeconds > 9 {
		t.Fatalf("state %q, summary %+v; want holding after 3 cuts for about 8.5 s", last, sum)
	}
}

// The path's round trip reaches the controller: on a 300 ms path cuts are
// 1.3 s apart, not half a second.
func TestSteeringTellsTheControllerThePathLength(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	far := core.DelayEstimate{HasBaseline: true, HasCurrent: true,
		Baseline: 300 * time.Millisecond, Current: 340 * time.Millisecond, Added: 40 * time.Millisecond}
	var cuts []time.Duration
	for now := time.Duration(0); now < 2*time.Second; now += 20 * time.Millisecond {
		rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, far)
		if rec.Event == "cut_delay" {
			cuts = append(cuts, now)
		}
		if rec.BaseNs != (300 * time.Millisecond).Nanoseconds() {
			t.Fatalf("telemetry base_ns %d, want 300 ms", rec.BaseNs)
		}
	}
	if len(cuts) != 2 || cuts[1]-cuts[0] != 1300*time.Millisecond {
		t.Fatalf("cuts at %v, want two, 1.3 s apart", cuts)
	}
}

func TestSteeringMeasuresProbeJitter(t *testing.T) {
	for _, tc := range []struct {
		swing time.Duration
		noisy bool
	}{{time.Millisecond, false}, {5 * time.Millisecond, false}, {20 * time.Millisecond, true}} {
		st, _ := newSteering(t, core.ControlConfig{})
		for i := 0; i < 100; i++ {
			at := time.Duration(i) * 20 * time.Millisecond
			st.onProbe(probe.Result{Seq: uint64(i), At: at, Sent: at, RTT: 20*time.Millisecond + time.Duration(i%2)*tc.swing})
			st.onProbe(probe.Result{Seq: uint64(1000 + i), At: at, Sent: at, Lost: true}) // losses carry no round trip
		}
		st.tick(2*time.Second, sending(2*time.Second, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, estimate(time.Millisecond))
		sum := st.summary()
		if got := time.Duration(sum.ProbeJitterMs * float64(time.Millisecond)); got != tc.swing || sum.Noisy != tc.noisy {
			t.Errorf("round trips swinging by %v: jitter %v, noisy %v; want %v, %v", tc.swing, got, sum.Noisy, tc.swing, tc.noisy)
		}
	}
}

// lossy builds the connection's counters for a sender at 20 Mbit/s that has
// had the given share of its packets retransmitted.
func lossy(at time.Duration, share float64) tcpinfo.Sample {
	s := sending(at, 2_500_000, 2_500_000, 0)
	s.Retrans = uint32(share * float64(s.BytesSent) / testMSS)
	return s
}

// Loss with a queue behind it is overload. One burst is one cut: the
// retransmits are not counted again afterwards.
func TestSteeringLossWithDelayCuts(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	queue := estimate(3 * time.Millisecond) // under the 10 ms threshold, but a queue
	now := time.Duration(0)
	run := func(until time.Duration, retrans uint32) (events []string) {
		for ; now < until; now += tick {
			rec := st.tick(now, sending(now, 2_500_000, 2_500_000, retrans), true, true, core.DelayEstimate{}, queue)
			if rec.Event != "" {
				events = append(events, rec.Event)
			}
		}
		return events
	}
	if events := run(time.Second, 0); len(events) != 0 {
		t.Fatalf("no loss, got %v", events)
	}
	// Two retransmits: under the count that matters.
	if events := run(1500*time.Millisecond, 2); len(events) != 0 {
		t.Fatalf("two retransmits, got %v", events)
	}
	// Forty in a second at 1,700 packets a second: over 0.5%, a real burst.
	if events := run(3*time.Second, 42); len(events) != 1 || events[0] != "cut_loss" {
		t.Fatalf("a burst of retransmits, got %v; want exactly one cut_loss", events)
	}
	if st.summary().LossCuts != 1 {
		t.Fatalf("summary %+v", st.summary())
	}
}

// Loss with no queue behind it is noise on the path, which slowing down does
// not cure: one packet in a hundred lost, with the delay calm, is not cut for.
func TestSteeringIgnoresLossWithoutDelay(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	for now := time.Duration(0); now < 20*time.Second; now += tick {
		rec := st.tick(now, lossy(now, 0.01), true, true, core.DelayEstimate{}, estimate(time.Millisecond))
		if rec.Event != "" || rec.Loss {
			t.Fatalf("at %v: %q (loss %v) for 1%% loss with no delay", now, rec.Event, rec.Loss)
		}
	}
	if st.rate < 2_000_000 {
		t.Fatalf("rate %d bytes/s after 20 s: the ramp should not have been held back", st.rate)
	}
}

// Heavy loss is overload whatever the delay says: a link with a very short
// queue overflows without ever showing much delay.
func TestSteeringHeavyLossCutsWithoutDelay(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	cuts, first := 0, time.Duration(0)
	for now := time.Duration(0); now < 5*time.Second; now += tick {
		rec := st.tick(now, lossy(now, 0.04), true, true, core.DelayEstimate{}, estimate(time.Millisecond))
		if rec.Event == "cut_loss" {
			if cuts == 0 {
				first = now
			}
			cuts++
		} else if rec.Event != "" {
			t.Fatalf("at %v: %q, want only loss cuts", now, rec.Event)
		}
	}
	// Fifteen retransmits take 375 packets at 4%: about a fifth of a second here.
	if cuts < 4 || first > 500*time.Millisecond {
		t.Fatalf("%d loss cuts, the first at %v; want one within half a second and one each wait after", cuts, first)
	}
}

func TestHeavyLossWindow(t *testing.T) {
	for _, c := range []struct {
		bytesPerSec uint64
		want        time.Duration
	}{
		{0, 5 * time.Second},
		{12_500, 5 * time.Second},  // 100 kbit/s: 1,000 packets take two minutes
		{724_000, 2 * time.Second}, // 5.8 Mbit/s: 500 packets a second
		{2_500_000, time.Second},   // 20 Mbit/s: 1,000 packets in 0.6 s
		{125_000_000, time.Second},
	} {
		if got := heavyLossWindow(testMSS, c.bytesPerSec); got < c.want-10*time.Millisecond || got > c.want+10*time.Millisecond {
			t.Errorf("at %d bytes/s: %v, want %v", c.bytesPerSec, got, c.want)
		}
	}
}

// A handful of retransmits among many packets is ordinary; it is not a burst.
func TestSteeringIgnoresTrivialLoss(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{StartRate: 12_500_000}) // 100 Mbit/s
	const tick = 20 * time.Millisecond
	for now := time.Duration(0); now < 2*time.Second; now += tick {
		// 8,600 packets a second; 5 retransmitted in all is 0.06%.
		retrans := uint32(0)
		if now > time.Second {
			retrans = 5
		}
		rec := st.tick(now, sending(now, 12_500_000, 12_500_000, retrans), true, true, core.DelayEstimate{}, estimate(0))
		if rec.Event != "" {
			t.Fatalf("at %v: %s for 5 retransmits in 8,600 packets", now, rec.Event)
		}
	}
}

func TestSteeringLossFromProbes(t *testing.T) {
	const tick = 20 * time.Millisecond
	calm := estimate(time.Millisecond)

	// Under the 10 ms threshold, but a queue: loss with this behind it counts.
	queue := estimate(3 * time.Millisecond)

	t.Run("probes that were getting through go missing", func(t *testing.T) {
		st, _ := newSteering(t, core.ControlConfig{})
		st.onProbe(probe.Result{Seq: 1, At: 900 * time.Millisecond, Sent: 880 * time.Millisecond, RTT: 20 * time.Millisecond})
		st.onProbe(probe.Result{Seq: 2, At: 1950 * time.Millisecond, Sent: 950 * time.Millisecond, Lost: true})
		now := 1960 * time.Millisecond
		if rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, queue); rec.Event != "" {
			t.Fatalf("one lost probe: %s, want nothing", rec.Event)
		}
		st.onProbe(probe.Result{Seq: 3, At: 2000 * time.Millisecond, Sent: 1000 * time.Millisecond, Lost: true})
		now = 2000 * time.Millisecond
		if rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, queue); rec.Event != "cut_loss" {
			t.Fatalf("two lost probes: %q, want cut_loss", rec.Event)
		}
		// A probe lost before that cut is reported late: already answered for.
		st.onProbe(probe.Result{Seq: 4, At: 2050 * time.Millisecond, Sent: 1050 * time.Millisecond, Lost: true})
		st.onProbe(probe.Result{Seq: 5, At: 2100 * time.Millisecond, Sent: 1100 * time.Millisecond, Lost: true})
		now = 2600 * time.Millisecond
		st.onProbe(probe.Result{Seq: 30, At: now, Sent: now - 20*time.Millisecond, RTT: 20 * time.Millisecond})
		if rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, queue); rec.Event != "" {
			t.Fatalf("probes lost before the last cut caused %s", rec.Event)
		}
	})

	t.Run("without a queue a few lost probes are noise, many are not", func(t *testing.T) {
		st, _ := newSteering(t, core.ControlConfig{})
		now := 1900 * time.Millisecond
		st.onProbe(probe.Result{Seq: 1, At: now, Sent: now - 20*time.Millisecond, RTT: 20 * time.Millisecond})
		st.tick(now, sending(now, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, calm)
		for i := 0; i < 4; i++ {
			at := 2000*time.Millisecond + time.Duration(i)*20*time.Millisecond
			st.onProbe(probe.Result{Seq: uint64(2 + i), At: at, Sent: at - time.Second, Lost: true})
			rec := st.tick(at, sending(at, 125_000, 125_000, 0), true, true, core.DelayEstimate{}, calm)
			if want := map[bool]string{false: "", true: "cut_loss"}[i == 3]; rec.Event != want {
				t.Fatalf("%d lost probes with no delay: %q, want %q", i+1, rec.Event, want)
			}
		}
	})

	t.Run("probes that never get through say nothing", func(t *testing.T) {
		st, _ := newSteering(t, core.ControlConfig{})
		for i := 0; i < 20; i++ {
			at := time.Second + time.Duration(i)*50*time.Millisecond
			st.onProbe(probe.Result{Seq: uint64(i), At: at, Sent: at - time.Second, Lost: true})
		}
		for now := time.Second; now < 2*time.Second; now += tick {
			rec := st.tick(now, sending(now, 125_000, 125_000, 0), true, true, estimate(0), core.DelayEstimate{})
			if rec.Event != "" {
				t.Fatalf("at %v: %s, though no probe was ever answered", now, rec.Event)
			}
		}
	})
}

// An adaptive send on loopback: nothing limits it but its own ceiling, so it
// must ramp from its opening rate up to that ceiling and deliver the file
// intact.
func TestAdaptiveSendRampsToItsCeiling(t *testing.T) {
	if !tcpInfoWorks() {
		t.Skip("TCP_INFO is not available on this system")
	}
	addr, root := startReceiverWith(t, false, true)
	path, content := randomFile(t, 1_500_000)
	telemetryPath := filepath.Join(t.TempDir(), "t.jsonl")

	const ceiling = 8_000_000
	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: path, RemoteName: "a.bin",
		Adaptive: true, RateBps: ceiling, Measure: MeasureOptions{TelemetryPath: telemetryPath}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "a.bin"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("received file differs from the one sent (read error: %v)", err)
	}
	c := res.Control
	if !res.Adaptive || c == nil {
		t.Fatalf("result %+v: want Adaptive with a control summary", res)
	}
	if c.PeakRateBps > ceiling || c.PeakRateBps < 2_000_000 {
		t.Errorf("peak rate %d bit/s: want a ramp from 1 Mbit/s towards the %d ceiling", c.PeakRateBps, ceiling)
	}
	if c.BudgetMs != 15 || c.ThresholdMs != 10 {
		t.Errorf("budget %v ms, threshold %v ms; want 15 and 10", c.BudgetMs, c.ThresholdMs)
	}
	// Starting at 1 Mbit/s and doubling each second, 1.5 MB takes over three
	// seconds; at the ceiling from the start it would take 1.5 s.
	if res.Seconds < 2.5 {
		t.Errorf("took %.1f s: the ramp cannot have started from 1 Mbit/s", res.Seconds)
	}

	records := readTelemetry(t, telemetryPath)
	header := records[0]["config"].(map[string]any)
	if records[0]["version"] != float64(3) || header["adaptive"] != true ||
		header["budget_ms"] != float64(15) || header["start_rate_bps"] != float64(1_000_000) ||
		header["crowded"] != "hold" || header["probe_interval_ms"] != float64(20) {
		t.Errorf("telemetry header %v", records[0])
	}
	ticks, lastRate := 0, 0.0
	for _, rec := range records {
		if rec["type"] != "ctl" {
			continue
		}
		ticks++
		rate := rec["rate_bps"].(float64)
		if rate > ceiling {
			t.Fatalf("ctl record allows %v bit/s, above the ceiling", rate)
		}
		if event, cut := rec["event"]; !cut && rate < lastRate {
			t.Fatalf("rate fell from %v to %v without a cut (%v)", lastRate, rate, event)
		}
		lastRate = rate
	}
	if ticks < 100 {
		t.Errorf("%d ctl records; want one per 20 ms sample", ticks)
	}
}

// Without echo probes the data connection's own round trip steers. On
// loopback a packet is 32 KB or more, so at the opening rate there are only
// a few packets a second and that signal reads tens of milliseconds too high
// unless the packet gap is taken off. The transfer must still ramp up.
func TestAdaptiveSendWithoutProbesStillRamps(t *testing.T) {
	if !tcpInfoWorks() {
		t.Skip("TCP_INFO is not available on this system")
	}
	addr, _ := startReceiverWith(t, false, false)
	path, _ := randomFile(t, 1_500_000)
	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: path, RemoteName: "b.bin",
		Adaptive: true, RateBps: 8_000_000})
	if err != nil {
		t.Fatal(err)
	}
	c := res.Control
	if c == nil || c.Signal != "tcp" {
		t.Fatalf("control summary %+v: want steering by the data connection", c)
	}
	if c.PeakRateBps < 2_000_000 {
		t.Errorf("peak rate %d bit/s after %.1f s: the rate did not ramp", c.PeakRateBps, res.Seconds)
	}
}

// A fixed-rate send is not steered.
func TestFixedSendHasNoControl(t *testing.T) {
	addr, _ := startReceiver(t, false)
	path, _ := randomFile(t, 200_000)
	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: path, RemoteName: "c.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Adaptive || res.Control != nil {
		t.Fatalf("fixed send reported control: %+v", res)
	}
}

// A path that goes silent teaches the controller nothing, and what it knew
// before is no guide to the path that comes back: the controller is left
// alone during the silence and replaced by a fresh one after it. (Measured on
// the bench before this rule: ten silent seconds took the rate from 19 to
// 0.4 Mbit/s, and it was 23 s after the path's return before it was back.)
func TestSteeringStartsAfreshAfterSilence(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	rebased := 0
	st.rebase = func(uint64) { rebased++ }
	const tick = 20 * time.Millisecond
	const rate = 2_400_000.0 // bytes/s the link carries
	flowing := func(now time.Duration, acked uint64) tcpinfo.Sample {
		return tcpinfo.Sample{BytesSent: acked + 60_000, BytesAcked: acked, Unacked: 40}
	}
	now, acked := time.Duration(0), uint64(0)
	var rec telemetry.Control
	run := func(until time.Duration, delivering bool, retrans uint32) {
		for ; now < until; now += tick {
			if delivering {
				acked += uint64(rate * tick.Seconds())
			}
			s := flowing(now, acked)
			s.Retrans = retrans
			rec = st.tick(now, s, true, true, core.DelayEstimate{}, estimate(time.Millisecond))
		}
	}
	// Up to speed: startup ends at a delay cut.
	run(8*time.Second, true, 0)
	st.tick(now, flowing(now, acked), true, true, core.DelayEstimate{}, estimate(30*time.Millisecond))
	run(10*time.Second, true, 0)
	if rec.State != "steady" {
		t.Fatalf("before the silence: %+v", rec)
	}

	// Nothing acknowledged: within the first two seconds the controller may
	// do as it likes; after them it is not run at all.
	run(10*time.Second+silenceAfter+tick, false, 0)
	if rec.State != "silent" {
		t.Fatalf("after %v with nothing acknowledged: %+v, want silent", silenceAfter, rec)
	}
	held, cuts := st.rate, st.cuts+st.lossCuts+st.backoffs
	run(20*time.Second, false, 0)
	if rec.State != "silent" || st.rate != held || st.cuts+st.lossCuts+st.backoffs != cuts {
		t.Fatalf("during the silence: %+v, rate %d -> %d", rec, held, st.rate)
	}

	// The path returns: a fresh controller at its start rate. Everything
	// that was in flight is then sent again, and that is not held against
	// the path that came back.
	fresh, err := core.NewController(core.ControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	start := fresh.Rate()
	fresh.Close()
	acked += 1448
	s := flowing(now, acked)
	s.Retrans = 5 // the attempts made during the silence
	rec = st.tick(now, s, true, true, core.DelayEstimate{}, estimate(time.Millisecond))
	if rec.Event != "restart" || rec.State != "startup" || rec.RateBps != start*8 || rebased != 1 {
		t.Fatalf("on the path's return: %+v, %d rebases; want a restart at %d bit/s", rec, rebased, start*8)
	}
	now += tick
	before := st.lossCuts
	run(now+3*time.Second, true, 5+40) // the 40 packets in flight, sent again
	if rec.State != "startup" || st.rate <= start || st.lossCuts != before {
		t.Fatalf("3 s after the return: %+v, rate %d (started at %d), %d loss cuts; want it ramping",
			rec, st.rate, start, st.lossCuts-before)
	}
	// Loss beyond that is the new path's, and counts.
	run(now+time.Second, true, 5+40+400)
	if st.lossCuts == before {
		t.Fatal("heavy loss after the return was forgiven too")
	}
	if sum := st.summary(); sum.Restarts != 1 {
		t.Fatalf("summary counts %d restarts, want 1", sum.Restarts)
	}
}

// Waiting for the receiver's verdict, with everything acknowledged, is not
// silence; neither is a pause shorter than the limit.
func TestSteeringQuietIsNotSilence(t *testing.T) {
	st, _ := newSteering(t, core.ControlConfig{})
	const tick = 20 * time.Millisecond
	now := time.Duration(0)
	for ; now < 5*time.Second; now += tick {
		rec := st.tick(now, tcpinfo.Sample{BytesSent: 1000, BytesAcked: 1000}, true, true,
			core.DelayEstimate{}, estimate(time.Millisecond))
		if rec.State == "silent" {
			t.Fatalf("at %v with nothing outstanding: %+v", now, rec)
		}
	}
	for ; now < 5*time.Second+silenceAfter-tick; now += tick {
		rec := st.tick(now, tcpinfo.Sample{BytesSent: 9000, BytesAcked: 1000, Unacked: 6}, true, true,
			core.DelayEstimate{}, estimate(time.Millisecond))
		if rec.State == "silent" {
			t.Fatalf("at %v, before the limit: %+v", now, rec)
		}
	}
	rec := st.tick(now, tcpinfo.Sample{BytesSent: 9000, BytesAcked: 9000}, true, true,
		core.DelayEstimate{}, estimate(time.Millisecond))
	if rec.Event == "restart" || st.restarts != 0 {
		t.Fatalf("a short pause was treated as a silence: %+v", rec)
	}
}
