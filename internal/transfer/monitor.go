package transfer

import (
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"netload/core"
	"netload/internal/probe"
	"netload/internal/tcpinfo"
	"netload/internal/telemetry"
	"netload/internal/wire"
)

// Measurement defaults.
const (
	// How often the data connection's kernel statistics are read.
	DefaultSampleInterval = 20 * time.Millisecond
	// The baseline is the smallest round trip seen in this long.
	DefaultBaselineWindow = 60 * time.Second
	// The current round trip is the smallest seen in this long. Probes arrive
	// less often than TCP readings, so their window is wider.
	DefaultTCPWindow   = 100 * time.Millisecond
	DefaultProbeWindow = 200 * time.Millisecond
)

// MeasureOptions tunes what a transfer measures about the path. Zero values
// select the defaults.
type MeasureOptions struct {
	// TelemetryPath, if set, receives every sample and estimate as JSON
	// lines (see package telemetry).
	TelemetryPath string

	SampleInterval time.Duration
	ProbeInterval  time.Duration
	// NoProbes turns the UDP echo probes off; only the data connection's own
	// round-trip time is then measured.
	NoProbes bool

	BaselineWindow time.Duration
	TCPWindow      time.Duration
	ProbeWindow    time.Duration
}

func (o *MeasureOptions) setDefaults() {
	if o.SampleInterval <= 0 {
		o.SampleInterval = DefaultSampleInterval
	}
	if o.ProbeInterval <= 0 {
		o.ProbeInterval = probe.DefaultInterval
	}
	if o.BaselineWindow <= 0 {
		o.BaselineWindow = DefaultBaselineWindow
	}
	if o.TCPWindow <= 0 {
		o.TCPWindow = DefaultTCPWindow
	}
	if o.ProbeWindow <= 0 {
		o.ProbeWindow = DefaultProbeWindow
	}
}

// SignalSummary describes the delay one signal saw being added during a
// transfer.
type SignalSummary struct {
	// Estimates counts the moments at which the signal had a measurement.
	Estimates  int     `json:"estimates"`
	BaselineMs float64 `json:"baseline_ms"`
	AddedP50Ms float64 `json:"added_p50_ms"`
	AddedP95Ms float64 `json:"added_p95_ms"`
	AddedMaxMs float64 `json:"added_max_ms"`
}

// DelaySummary is what a transfer measured about the delay on its path.
type DelaySummary struct {
	// TCP is measured from the data connection's own round-trip time.
	TCP *SignalSummary `json:"tcp,omitempty"`
	// Probe is measured by separate small echo packets: what another flow
	// on the same path experienced.
	Probe  *SignalSummary `json:"probe,omitempty"`
	Probes *probe.Stats   `json:"probes,omitempty"`
}

// signal is one estimator and what it has reported so far.
type signal struct {
	est      *core.DelayEstimator
	addedMs  []float32
	baseline time.Duration
}

func (s *signal) observe(nowNs uint64) (telemetry.Signal, core.DelayEstimate) {
	e := s.est.Estimate(nowNs)
	var out telemetry.Signal
	if e.HasBaseline {
		us := e.Baseline.Microseconds()
		out.BaselineUs = &us
	}
	if e.HasCurrent {
		us := e.Current.Microseconds()
		out.CurrentUs = &us
	}
	if e.Valid() {
		us := e.Added.Microseconds()
		out.AddedUs = &us
		s.addedMs = append(s.addedMs, float32(e.Added.Seconds()*1e3))
		s.baseline = e.Baseline
	}
	return out, e
}

func (s *signal) summary() *SignalSummary {
	if len(s.addedMs) == 0 {
		return nil
	}
	sorted := append([]float32(nil), s.addedMs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	at := func(q float64) float64 {
		return float64(sorted[min(len(sorted)-1, int(q*float64(len(sorted))))])
	}
	return &SignalSummary{
		Estimates:  len(sorted),
		BaselineMs: s.baseline.Seconds() * 1e3,
		AddedP50Ms: at(0.50),
		AddedP95Ms: at(0.95),
		AddedMaxMs: float64(sorted[len(sorted)-1]),
	}
}

// monitor measures the path while a transfer runs: it reads the data
// connection's statistics on a timer, runs the echo prober, feeds both into
// delay estimators and logs everything. If it is given a controller it also
// steers: each reading goes to the controller, and the rate that comes back
// is applied to the sender.
type monitor struct {
	conn  *net.TCPConn
	opts  MeasureOptions
	epoch time.Time
	log   *telemetry.Writer

	mu            sync.Mutex // guards everything below up to prober
	tcp, probe    signal
	haveTCP       bool
	lastDelivered uint32
	steer         *steering // nil: the rate is fixed
	path          pathWatch
	// pathBack: this monitor closed the connection because the path had
	// come back without the connection noticing. unclaimed until the sender
	// has been told (takePathBack).
	pathBack, unclaimed bool

	prober *probe.Prober
	stop   chan struct{}
	done   chan struct{}

	// Set by pause: the monitor has stopped measuring, and these hold what
	// it and the connections before it saw.
	paused   bool
	pausedAt time.Duration
	probes   *probe.Stats
	control  *ControlSummary
	finished bool
}

// startMonitor begins measuring. log may be nil (no telemetry file); accept
// carries the probe session the receiver offered, if any; steer may be nil
// (the rate is fixed). The monitor takes over steer's controller and closes
// it when paused.
//
// prev is the monitor of the connection before this one, already paused, or
// nil for the first. A later monitor measures from nothing (the path may be
// a different one) but keeps the first one's clock, and its totals include
// everything the earlier ones saw. offset is where in the file this
// connection starts; attempt counts connections from 1.
//
// conn is the socket itself, not the encrypted connection on top of it: the
// monitor reads its statistics and, at most, closes it. probeKey signs the
// echo probes; both ends derived it from the encrypted connection.
func startMonitor(conn *net.TCPConn, opts MeasureOptions, log *telemetry.Writer,
	accept wire.Accept, probeKey probe.Key, cfg telemetry.Config, steer *steering, prev *monitor,
	attempt int, offset int64) (*monitor, error) {
	opts.setDefaults()
	m := &monitor{conn: conn, opts: opts, log: log, steer: steer,
		stop: make(chan struct{}), done: make(chan struct{})}
	if prev != nil {
		m.tcp.addedMs, m.tcp.baseline = prev.tcp.addedMs, prev.tcp.baseline
		m.probe.addedMs, m.probe.baseline = prev.probe.addedMs, prev.probe.baseline
		m.probes = prev.probes
		if steer != nil {
			steer.inherit(prev.steer)
		}
	}
	if steer != nil {
		// Called from steer.tick, which runs with m.mu held.
		steer.rebase = func(nowNs uint64) {
			m.tcp.est.Rebase(nowNs)
			m.probe.est.Rebase(nowNs)
		}
	}

	var err error
	if m.tcp.est, err = core.NewDelayEstimator(opts.BaselineWindow, opts.TCPWindow); err != nil {
		return nil, err
	}
	if m.probe.est, err = core.NewDelayEstimator(opts.BaselineWindow, opts.ProbeWindow); err != nil {
		m.tcp.est.Close()
		return nil, err
	}

	if prev != nil {
		m.epoch = prev.epoch
	} else {
		m.epoch = time.Now()
	}
	startUnix, startMono := m.epoch.UnixNano(), telemetry.MonotonicNs()

	// Probes go to the host the data connection is already talking to, on the
	// port the receiver named; never anywhere else.
	if session, err := probe.ParseSession(accept.ProbeSession); err == nil && !opts.NoProbes &&
		accept.ProbePort > 0 && accept.ProbePort < 65536 {
		if remote, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
			addr := net.JoinHostPort(remote.IP.String(), strconv.Itoa(accept.ProbePort))
			if remote.Zone != "" {
				addr = net.JoinHostPort(remote.IP.String()+"%"+remote.Zone, strconv.Itoa(accept.ProbePort))
			}
			// If the prober cannot start, the transfer goes on without it.
			m.prober, _ = probe.Start(addr, session, probeKey, opts.ProbeInterval, m.now, m.onProbe)
		}
	}

	cfg.SampleIntervalMs = ms(opts.SampleInterval)
	cfg.ProbeIntervalMs = ms(opts.ProbeInterval)
	cfg.Probing = m.prober != nil
	cfg.BaselineWindowMs = ms(opts.BaselineWindow)
	cfg.TCPWindowMs = ms(opts.TCPWindow)
	cfg.ProbeWindowMs = ms(opts.ProbeWindow)
	if prev == nil {
		m.log.Write(telemetry.Header{Type: "header", Version: telemetry.FormatVersion,
			StartUnixNs: startUnix, StartMonoNs: startMono, Config: cfg})
	} else {
		why := ""
		if prev.pathBack {
			why = telemetry.WhyPathBack
		}
		m.log.Write(telemetry.Reconnect{Type: "reconnect", TNs: int64(m.now()),
			Attempt: attempt, Offset: offset, LostNs: int64(prev.pausedAt), Why: why})
	}

	go m.run()
	return m, nil
}

func ms(d time.Duration) float64 { return d.Seconds() * 1e3 }

func (m *monitor) now() time.Duration { return time.Since(m.epoch) }

func (m *monitor) run() {
	defer close(m.done)
	ticker := time.NewTicker(m.opts.SampleInterval)
	defer ticker.Stop()
	flushEvery := max(1, int(time.Second/m.opts.SampleInterval))
	for tick := 1; ; tick++ {
		m.sample()
		if tick%flushEvery == 0 {
			m.log.Flush()
		}
		select {
		case <-m.stop:
			return
		case <-ticker.C:
		}
	}
}

// sample takes one reading of the data connection and records both
// estimators' output.
func (m *monitor) sample() {
	now := m.now()
	s, err := tcpinfo.Read(m.conn)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		// The kernel's round-trip time only changes when an acknowledgement
		// arrives. Feeding the same stale value again would make an idle
		// connection look like a steady one.
		fresh := !m.haveTCP || s.Delivered != m.lastDelivered
		m.haveTCP, m.lastDelivered = true, s.Delivered
		m.path.onSample(now, s)
		if fresh {
			m.tcp.est.OnSample(uint64(now), s.RTT)
		}
		m.log.Write(telemetry.TCP{
			Type: "tcp", TNs: int64(now), Fresh: fresh,
			RTTUs: s.RTT.Microseconds(), RTTVarUs: s.RTTVar.Microseconds(),
			MinRTTUs: s.MinRTT.Microseconds(), DeliveryBps: s.DeliveryRate * 8,
			AppLimited: s.AppLimited, BytesAcked: s.BytesAcked, BytesSent: s.BytesSent,
			NotSentBytes: s.NotSent, Unacked: s.Unacked, Cwnd: s.Cwnd, Retrans: s.Retrans,
		})
	}
	tcpSignal, tcpEst := m.tcp.observe(uint64(now))
	probeSignal, probeEst := m.probe.observe(uint64(now))
	m.log.Write(telemetry.Estimate{Type: "est", TNs: int64(now), TCP: tcpSignal, Probe: probeSignal})
	if m.steer != nil {
		m.log.Write(m.steer.tick(now, s, err == nil, m.prober != nil, tcpEst, probeEst))
	}
}

// onProbe receives each probe's outcome from the prober.
func (m *monitor) onProbe(r probe.Result) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.steer != nil {
		m.steer.onProbe(r)
	}
	if m.path.onProbe(r) && !m.pathBack {
		// The path is back and the connection is still waiting on its timer
		// (pathwatch.go). Closing it fails whatever the sender is doing with
		// it, at once; the sender then asks why (takePathBack). Closed with
		// a reset, so that the kernel does not go on retransmitting what
		// the new connection is about to send, and the receiver learns the
		// old connection is over.
		m.pathBack, m.unclaimed = true, true
		m.conn.SetLinger(0)
		m.conn.Close()
	}
	if r.Lost {
		m.log.Write(telemetry.Probe{Type: "probe", TNs: int64(r.At), Seq: r.Seq, Lost: true})
		return
	}
	m.probe.est.OnSample(uint64(r.At), r.RTT)
	m.log.Write(telemetry.Probe{Type: "probe", TNs: int64(r.At), Seq: r.Seq,
		RTTUs: max(r.RTT.Microseconds(), 1)})
}

// takePathBack reports whether this monitor closed its connection because
// the path had come back. It says so once.
func (m *monitor) takePathBack() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	was := m.unclaimed
	m.unclaimed = false
	return was
}

// pause stops measuring and steering on this connection, keeping what was
// seen for the monitor of the next connection, or for finish. It is safe to
// call more than once.
func (m *monitor) pause() {
	if m == nil || m.paused {
		return
	}
	m.paused = true
	if m.prober != nil {
		stats := m.prober.Stop()
		if m.probes != nil {
			stats.Sent += m.probes.Sent
			stats.Received += m.probes.Received
			stats.Lost += m.probes.Lost
		}
		m.probes = &stats
	}
	close(m.stop)
	<-m.done

	m.mu.Lock()
	defer m.mu.Unlock()
	m.pausedAt = m.now()
	if m.steer != nil {
		m.control = m.steer.summary()
		m.steer.ctl.Close()
	}
	m.tcp.est.Close()
	m.probe.est.Close()
	m.log.Flush()
}

// finish ends the measurements of a whole transfer: it pauses this monitor,
// the last connection's, and returns what all the connections saw, how the
// rate was steered if it was, and any error writing the telemetry file. It
// is safe to call more than once; later calls return nothing.
func (m *monitor) finish() (*DelaySummary, *ControlSummary, error) {
	if m == nil || m.finished {
		return nil, nil, nil
	}
	m.pause()
	m.finished = true

	m.mu.Lock()
	defer m.mu.Unlock()
	summary := &DelaySummary{Probes: m.probes}
	end := telemetry.End{Type: "end", TNs: int64(m.now())}
	if m.probes != nil {
		end.ProbesSent, end.ProbesReceived, end.ProbesLost = m.probes.Sent, m.probes.Received, m.probes.Lost
	}
	if c := m.control; c != nil {
		end.Cuts, end.LossCuts, end.Backoffs, end.Rebases = c.Cuts, c.LossCuts, c.Backoffs, c.Rebases
	}
	m.log.Write(end)
	err := m.log.Close()

	summary.TCP = m.tcp.summary()
	summary.Probe = m.probe.summary()
	return summary, m.control, err
}
