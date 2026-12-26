package transfer

import (
	"time"

	"netload/core"
	"netload/internal/probe"
	"netload/internal/tcpinfo"
	"netload/internal/telemetry"
)

// Steering: what the monitor measures, turned into the controller's input.
// The controller itself (the decision rule) lives in the C++ core; this file
// only prepares what it is told and applies what it answers.

const (
	// DefaultBudget is the delay netload may add for other traffic.
	DefaultBudget = 15 * time.Millisecond

	// The send and delivery rates are measured over a window long enough to
	// hold this many packets, so that one packet more or less cannot swing
	// the result by more than a few percent...
	ratePackets = 40
	// ...but never shorter or longer than this.
	minRateWindow = 200 * time.Millisecond
	maxRateWindow = 2 * time.Second

	// Packets are lost for two reasons: a queue overflowing, which is
	// overload, and noise on the path (radio, a bad cable), which is not and
	// which slowing down does not cure. Loss counts as overload in two cases.
	//
	// With a queue behind it: since the last cut and within the last second,
	// at least this many packets were retransmitted, they were at least this
	// share of everything sent...
	lossWindow         = time.Second
	lossMinRetransmits = 3
	lossMinShare       = 0.005
	// ...or at least this many echo probes, sent since the last cut, were
	// given up on within the last second...
	lossMinProbes = 2
	// ...and the added delay is at least this share of the cut threshold: a
	// quarter of the way to a cut, which noise alone does not produce. With
	// no delay measurement at all, the loss counts by itself.
	lossDelayShare = 0.25

	// Heavy: whatever the delay says, more than this share of the packets
	// sent since the last cut were retransmitted, and at least this many.
	// (A link with a very short queue overflows without ever showing much
	// delay.) The numbers are set so that a path losing one packet in a
	// hundred to noise does not look like this: retransmissions come in
	// bursts, and on the test bench 1% loss showed as over 2% of 500 packets
	// about every six seconds, but never as over 3% of 1,000. The window is
	// the time it takes to send heavyLossSpan packets, between lossWindow
	// and maxLossWindow.
	heavyLossShare   = 0.03
	heavyLossPackets = 15
	heavyLossSpan    = 1000
	maxLossWindow    = 5 * time.Second
	// For echo probes, heavy is this many given up on within the last second
	// (fifty are sent).
	heavyLossProbes = 4

	// Lost probes only mean something while probes are getting through at
	// all: if none has been answered for this long, UDP is not passing and
	// the probes say nothing about the path's load.
	probeSilence = 2 * time.Second

	// How much history of the connection's counters is kept.
	counterHistory = maxLossWindow + 500*time.Millisecond

	// The path has gone silent when data is waiting to be acknowledged and
	// nothing has been for this long. (At the slowest rate netload sends, a
	// packet leaves every 0.12 s.) Nothing can be learned about the path
	// while it is silent, so the controller is left alone; and what it knew
	// before is no guide to the path that comes back, so it starts afresh
	// then, as it does on a new connection.
	silenceAfter = 2 * time.Second
)

// ControlSummary describes how a transfer's rate was steered.
type ControlSummary struct {
	BudgetMs float64 `json:"budget_ms"`
	// ThresholdMs is the added delay above which the rate was cut.
	ThresholdMs float64 `json:"threshold_ms"`
	// Cuts counts rate cuts for added delay; LossCuts for packet loss;
	// Backoffs for having no measurement to go on.
	Cuts     int `json:"cuts"`
	LossCuts int `json:"loss_cuts"`
	Backoffs int `json:"backoffs"`
	// StartupSeconds is how long the initial ramp lasted (until the first cut
	// or the ceiling); zero if it never ended.
	StartupSeconds float64 `json:"startup_seconds"`
	PeakRateBps    uint64  `json:"peak_rate_bps"`
	FinalRateBps   uint64  `json:"final_rate_bps"`
	// Signal is what the controller was steered by: "probe" (echo probes),
	// "tcp" (the data connection's own round trip), or "probe+tcp" if it had
	// to switch between them.
	Signal string `json:"signal,omitempty"`
	// Crowded is the policy for when other traffic keeps the queue full:
	// "hold" or "yield". HeldSeconds is how long the rate was held under
	// "hold".
	Crowded     string  `json:"crowded"`
	HeldSeconds float64 `json:"held_seconds,omitempty"`
	// Rebases counts the times the controller decided the path itself had
	// got longer and had the baseline measured afresh.
	Rebases int `json:"rebases,omitempty"`
	// Restarts counts the times the path went silent and came back on the
	// same connection, after which the rate was started afresh.
	Restarts int `json:"restarts,omitempty"`
	// ProbeJitterMs is how much one echo probe's round trip typically
	// differed from the next one's (the mean difference). Noisy is set when
	// that is large enough to have caused needless cuts: the transfer may
	// have been slower than the path allowed.
	ProbeJitterMs float64 `json:"probe_jitter_ms,omitempty"`
	Noisy         bool    `json:"noisy,omitempty"`
}

// A path counts as noisy when the round trip of neighbouring probes differs,
// on average, by more than this share of the cut threshold. With ten probes
// in each measuring window, needless cuts start a little above this (PLAN.md,
// "M5 results").
const noisyShare = 0.7

// counters is one reading of the data connection's running totals.
type counters struct {
	at      time.Duration
	sent    uint64
	acked   uint64
	retrans uint32
}

// steering is the monitor's control state. The monitor's mutex guards it.
type steering struct {
	ctl *core.Controller
	// cfg is what ctl was made from, for making another (restart).
	cfg     core.ControlConfig
	setRate func(bps uint64) error
	// rebase starts the delay estimators' baselines afresh; the monitor,
	// which owns them, supplies it.
	rebase func(nowNs uint64)
	mss    int
	budget time.Duration
	yield  bool // yield rather than hold when crowded

	history []counters

	rate      uint64 // bytes per second currently allowed
	lastCut   time.Duration
	hasCut    bool
	lost      []lostProbe // probes lost since the last cut
	lastReply time.Duration
	hasReply  bool

	threshold      time.Duration
	cuts, lossCuts int
	backoffs       int
	rebases        int
	held           time.Duration
	lastTick       time.Duration
	startupEnd     time.Duration
	// Difference between neighbouring probes' round trips.
	prevRTT   time.Duration
	hasPrev   bool
	jitterSum time.Duration
	jitterN   int
	peak      uint64
	usedProbe bool
	usedTCP   bool

	// Silence: when the receiver last acknowledged anything (or nothing was
	// waiting to be), and whether the path counts as silent now.
	acked       uint64
	progressAt  time.Duration
	hasProgress bool
	silent      bool
	restarts    int
	// forgiven: the connection's retransmission count up to which
	// retransmissions are the silence's, not the returned path's (restart).
	forgiven uint32

	// report, if set, is told the state after every tick and the events
	// worth showing.
	report    *reporter
	lastState core.ControlState
	ticked    bool
}

// inherit carries the running totals of an earlier connection's steering
// into this one, so that the summary at the end covers the whole transfer.
// Everything the controller steers by starts from nothing.
func (st *steering) inherit(prev *steering) {
	if prev == nil {
		return
	}
	st.cuts, st.lossCuts, st.backoffs, st.rebases = prev.cuts, prev.lossCuts, prev.backoffs, prev.rebases
	st.restarts = prev.restarts
	st.held, st.startupEnd = prev.held, prev.startupEnd
	st.jitterSum, st.jitterN = prev.jitterSum, prev.jitterN
	st.peak = max(st.peak, prev.peak)
	st.usedProbe, st.usedTCP = prev.usedProbe, prev.usedTCP
	st.threshold = prev.threshold
}

// tell passes one tick's outcome on to whoever is watching the transfer.
func (st *steering) tell(in core.ControlInput, out core.ControlOutput, delivered uint64, haveRates bool) {
	if st.report == nil {
		return
	}
	st.report.update(func(s *Status) {
		s.RateBps = out.Rate * 8
		s.HasDelay, s.Added = in.HasDelay, in.Added
		s.Control = out.State.String()
		s.Limited = out.Limited
		if haveRates {
			s.DeliveredBps = delivered * 8
		}
	})
	rate := FormatRate(out.Rate * 8)
	switch out.Event {
	case core.ControlCutDelay:
		st.report.event(true, "cut to %s: added delay reached %.0f ms", rate, ms(in.Added))
	case core.ControlCutLoss:
		st.report.event(true, "cut to %s: packets were being lost", rate)
	case core.ControlBackoff:
		st.report.event(false, "slowed to %s: no delay measurements to go on", rate)
	case core.ControlRebase:
		st.report.event(false, "the path's own delay changed: measuring it afresh")
	}
	holding := out.State == core.ControlHolding
	wasHolding := st.ticked && st.lastState == core.ControlHolding
	switch {
	case holding && !wasHolding:
		st.report.event(false, "other traffic is keeping the link's queue full: holding %s", rate)
	case !holding && wasHolding:
		st.report.event(false, "the other traffic eased: climbing again")
	}
	st.lastState, st.ticked = out.State, true
}

// lostProbe is an echo probe that was never answered.
type lostProbe struct {
	sent    time.Duration // when it left
	givenUp time.Duration // when it was declared lost (about a second later)
}

// rateWindow is how far back the send and delivery rates are measured when
// sending at bytesPerSec.
func rateWindow(mss int, bytesPerSec uint64) time.Duration {
	if bytesPerSec == 0 {
		return maxRateWindow
	}
	w := time.Duration(float64(ratePackets*mss) / float64(bytesPerSec) * float64(time.Second))
	return min(max(w, minRateWindow), maxRateWindow)
}

// withoutPacketGap corrects the delay measured on the data connection itself.
//
// A receiver acknowledges every second packet, so the first of each pair
// waits for the next one to arrive: one gap between packets. The kernel's
// round-trip time includes that wait, and the gap grows as the rate falls, so
// left alone a slower sender would appear to cause more delay (PLAN.md,
// "M3 results"). The gap is one packet's worth of time at the rate being sent.
func withoutPacketGap(added time.Duration, mss int, bytesPerSec uint64) time.Duration {
	if bytesPerSec == 0 {
		return 0
	}
	gap := time.Duration(float64(mss) / float64(bytesPerSec) * float64(time.Second))
	return max(added-gap, 0)
}

// remember records the connection's totals and forgets old readings.
func (st *steering) remember(now time.Duration, s tcpinfo.Sample) {
	st.history = append(st.history, counters{at: now, sent: s.BytesSent, acked: s.BytesAcked,
		retrans: max(s.Retrans, st.forgiven)})
	drop := 0
	for drop < len(st.history)-1 && now-st.history[drop+1].at >= counterHistory {
		drop++
	}
	if drop > 0 {
		st.history = st.history[:copy(st.history, st.history[drop:])]
	}
}

// before returns the newest reading taken at or before `at`.
func (st *steering) before(at time.Duration) (counters, bool) {
	for i := len(st.history) - 1; i >= 0; i-- {
		if st.history[i].at <= at {
			return st.history[i], true
		}
	}
	return counters{}, false
}

// rates returns bytes per second sent and acknowledged over the last window,
// or ok=false until that much history exists.
func (st *steering) rates(now, window time.Duration) (sent, delivered uint64, span time.Duration, ok bool) {
	if len(st.history) == 0 {
		return 0, 0, 0, false
	}
	latest := st.history[len(st.history)-1]
	old, found := st.before(now - window)
	if !found || latest.at <= old.at {
		return 0, 0, 0, false
	}
	// A window that opens before the first acknowledgement has come back
	// counts a round trip in which nothing could be delivered, and reads
	// "delivered" low by that much: at the start of a transfer that looks
	// like an overloaded link.
	if old.acked == 0 {
		return 0, 0, 0, false
	}
	span = latest.at - old.at
	perSec := func(a, b uint64) uint64 {
		if a <= b {
			return 0
		}
		return uint64(float64(a-b) / span.Seconds())
	}
	return perSec(latest.sent, old.sent), perSec(latest.acked, old.acked), span, true
}

// heavyLossWindow is how far back heavy loss is judged when sending at
// bytesPerSec: long enough to send heavyLossSpan packets.
func heavyLossWindow(mss int, bytesPerSec uint64) time.Duration {
	if bytesPerSec == 0 {
		return maxLossWindow
	}
	w := time.Duration(float64(heavyLossSpan*mss) / float64(bytesPerSec) * float64(time.Second))
	return min(max(w, lossWindow), maxLossWindow)
}

// retransmitted returns how many packets were retransmitted, and how many
// sent, within the last window and since the last cut.
func (st *steering) retransmitted(now, window time.Duration) (retrans, packets float64) {
	if len(st.history) == 0 {
		return 0, 0
	}
	since := now - window
	if st.hasCut && st.lastCut > since {
		since = st.lastCut
	}
	latest := st.history[len(st.history)-1]
	old, found := st.before(since)
	if !found {
		old = st.history[0]
	}
	if latest.retrans <= old.retrans || latest.sent <= old.sent {
		return 0, 0
	}
	return float64(latest.retrans - old.retrans), float64(latest.sent-old.sent) / float64(max(st.mss, 1))
}

// losing reports whether packets are being lost in a way that means the path
// is overloaded: with a queue behind the loss, or heavily. added is the delay
// being added now, if hasDelay. Only losses since the last cut count, so one
// overflow leads to one cut, not a string of them.
func (st *steering) losing(now time.Duration, hasDelay bool, added time.Duration) bool {
	queued := !hasDelay || st.threshold <= 0 ||
		float64(added) >= lossDelayShare*float64(st.threshold)

	if retrans, packets := st.retransmitted(now, lossWindow); queued &&
		retrans >= lossMinRetransmits && retrans >= lossMinShare*packets {
		return true
	}
	if retrans, packets := st.retransmitted(now, heavyLossWindow(st.mss, st.rate)); retrans >= heavyLossPackets && retrans > heavyLossShare*packets {
		return true
	}

	// A probe is only declared lost a second after it left, so the probes
	// are windowed by when the loss became known. onProbe has already left
	// out any that were sent before the last cut.
	if st.hasReply && now-st.lastReply <= probeSilence {
		lost := 0
		for _, p := range st.lost {
			if p.givenUp >= now-lossWindow {
				lost++
			}
		}
		if lost >= heavyLossProbes || (queued && lost >= lossMinProbes) {
			return true
		}
	}
	return false
}

// onProbe notes one probe's outcome for loss detection.
func (st *steering) onProbe(r probe.Result) {
	if !r.Lost {
		st.lastReply, st.hasReply = r.At, true
		if st.hasPrev {
			st.jitterSum += (r.RTT - st.prevRTT).Abs()
			st.jitterN++
		}
		st.prevRTT, st.hasPrev = r.RTT, true
		return
	}
	if st.hasCut && r.Sent <= st.lastCut {
		return // lost before the last cut: already answered for
	}
	st.lost = append(st.lost, lostProbe{sent: r.Sent, givenUp: r.At})
	if len(st.lost) > 64 {
		st.lost = st.lost[len(st.lost)-64:]
	}
}

// watch follows whether anything is being acknowledged. It reports true at
// the moment a silent path starts delivering again.
func (st *steering) watch(now time.Duration, s tcpinfo.Sample) (returned bool) {
	moved := !st.hasProgress || s.BytesAcked != st.acked
	waiting := s.Unacked > 0 || s.NotSent > 0
	st.acked, st.hasProgress = s.BytesAcked, true
	switch {
	case moved || !waiting:
		returned = st.silent && moved
		if returned && st.report != nil {
			st.report.event(false, "the path is back after %.0f s: starting the rate afresh",
				(now - st.progressAt).Seconds())
		}
		st.silent, st.progressAt = false, now
	case !st.silent && now-st.progressAt >= silenceAfter:
		st.silent = true
		if st.report != nil {
			st.report.event(false, "nothing has been acknowledged for %.0f s: waiting for the path",
				silenceAfter.Seconds())
		}
	}
	return returned
}

// restart replaces the controller with a new one at its start rate, and
// forgets what was measured before now: the retransmissions and lost probes
// of the silence are not the load of the path that came back. That includes
// retransmissions still to come: everything that was in flight when the path
// went silent is sent again in the first moments after its return (103
// packets within half a second on the test bench, which a new controller
// would read as heavy loss).
func (st *steering) restart(now time.Duration, s tcpinfo.Sample) {
	ctl, err := core.NewController(st.cfg)
	if err != nil {
		return // out of memory: the old controller finds its own way back
	}
	st.ctl.Close()
	st.ctl = ctl
	st.restarts++
	st.forgiven = s.Retrans + s.Unacked
	st.history = st.history[:copy(st.history, st.history[len(st.history)-1:])]
	st.history[0].retrans = st.forgiven
	st.lost = st.lost[:0]
	st.lastCut, st.hasCut = now, true
	if st.rebase != nil {
		st.rebase(uint64(now))
	}
	if rate := ctl.Rate(); rate != st.rate {
		st.rate = rate
		_ = st.setRate(rate * 8)
	}
}

// idle is a tick on a silent path: the controller is not run.
func (st *steering) idle(now time.Duration) telemetry.Control {
	st.lastTick = now
	if st.report != nil {
		st.report.update(func(s *Status) {
			s.Control, s.HasDelay, s.Limited, s.DeliveredBps = stateSilent, false, false, 0
		})
	}
	return telemetry.Control{Type: "ctl", TNs: int64(now), RateBps: st.rate * 8, State: stateSilent}
}

// stateSilent stands in for the controller's state, in the telemetry and to
// whoever is watching, while the path is silent.
const stateSilent = "silent"

// tick runs the controller once and applies its answer. haveTCP says s is a
// reading taken just now; the estimates are the two delay signals as of now.
func (st *steering) tick(now time.Duration, s tcpinfo.Sample, haveTCP, probing bool,
	tcpEst, probeEst core.DelayEstimate) telemetry.Control {
	restarted := false
	if haveTCP {
		st.remember(now, s)
		if st.watch(now, s) {
			st.restart(now, s)
			restarted = true
		}
	}
	if st.silent {
		return st.idle(now)
	}
	window := rateWindow(st.mss, st.rate)
	sent, delivered, span, haveRates := st.rates(now, window)

	var in core.ControlInput
	rec := telemetry.Control{Type: "ctl", TNs: int64(now)}

	// The echo probes steer: they see what other traffic sees. The data
	// connection's own round trip stands in whenever the probes have nothing
	// to say (switched off, blocked, or all lost just now).
	switch {
	case probing && probeEst.Valid():
		in.HasDelay, in.Added, in.BaseRTT = true, probeEst.Added, probeEst.Baseline
		rec.Signal = "probe"
		st.usedProbe = true
	case tcpEst.Valid():
		in.BaseRTT = tcpEst.Baseline
		pace := st.rate
		if haveRates && sent > 0 {
			pace = min(sent, st.rate) // the gap follows what is really being sent
		}
		in.HasDelay, in.Added = true, withoutPacketGap(tcpEst.Added, st.mss, pace)
		rec.Signal = "tcp"
		st.usedTCP = true
	}
	if in.HasDelay {
		ns := in.Added.Nanoseconds()
		rec.AddedNs, rec.BaseNs = &ns, in.BaseRTT.Nanoseconds()
	}
	if st.rate > 0 {
		in.Packet = time.Duration(float64(st.mss) / float64(st.rate) * float64(time.Second))
		rec.PacketNs = in.Packet.Nanoseconds()
	}
	in.Loss = st.losing(now, in.HasDelay, in.Added)
	rec.Loss = in.Loss
	if haveRates {
		in.HasRates, in.SentRate, in.DeliveredRate, in.RateWindow = true, sent, delivered, span
		sentBps, deliveredBps := sent*8, delivered*8
		rec.SentBps, rec.DeliveredBps = &sentBps, &deliveredBps
		rec.WindowNs = span.Nanoseconds()
	}

	out := st.ctl.Tick(uint64(now), in)
	st.threshold = out.Threshold
	if out.State == core.ControlHolding {
		st.held += now - st.lastTick
	}
	st.lastTick = now

	switch out.Event {
	case core.ControlCutDelay:
		st.cuts++
	case core.ControlCutLoss:
		st.lossCuts++
	case core.ControlBackoff:
		st.backoffs++
	case core.ControlRebase:
		// The delay that would not go away is the path, not a queue: both
		// signals' baselines describe a path that no longer exists.
		st.rebases++
		if st.rebase != nil {
			st.rebase(uint64(now))
		}
	}
	if out.Event.IsCut() {
		st.lastCut, st.hasCut = now, true
		st.lost = st.lost[:0]
	}
	if st.startupEnd == 0 && out.State == core.ControlSteady {
		st.startupEnd = max(now, 1)
	}
	if out.Rate != st.rate {
		st.rate = out.Rate
		// A rate the kernel refuses (kernel pacing only) leaves the previous
		// one in force; the next change tries again.
		_ = st.setRate(out.Rate * 8)
	}
	st.peak = max(st.peak, out.Rate)

	rec.RateBps = out.Rate * 8
	rec.State = out.State.String()
	rec.Event = out.Event.String()
	if restarted && rec.Event == "" {
		rec.Event = "restart"
	}
	rec.Limited, rec.Frozen = out.Limited, out.Frozen
	st.tell(in, out, delivered, haveRates)
	return rec
}

func (st *steering) summary() *ControlSummary {
	sum := &ControlSummary{
		BudgetMs:       ms(st.budget),
		ThresholdMs:    ms(st.threshold),
		Cuts:           st.cuts,
		LossCuts:       st.lossCuts,
		Backoffs:       st.backoffs,
		StartupSeconds: st.startupEnd.Seconds(),
		PeakRateBps:    st.peak * 8,
		FinalRateBps:   st.rate * 8,
		Crowded:        "hold",
		HeldSeconds:    st.held.Seconds(),
		Rebases:        st.rebases,
		Restarts:       st.restarts,
	}
	if st.yield {
		sum.Crowded = "yield"
	}
	if st.jitterN > 0 {
		jitter := st.jitterSum / time.Duration(st.jitterN)
		sum.ProbeJitterMs = ms(jitter)
		sum.Noisy = st.usedProbe && st.threshold > 0 &&
			float64(jitter) > noisyShare*float64(st.threshold)
	}
	switch {
	case st.usedProbe && st.usedTCP:
		sum.Signal = "probe+tcp"
	case st.usedProbe:
		sum.Signal = "probe"
	case st.usedTCP:
		sum.Signal = "tcp"
	}
	return sum
}
