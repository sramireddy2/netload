// Package telemetry writes what a transfer measured to a file, one JSON object
// per line.
//
// Every line has a "type" and, except the header, a "t_ns": nanoseconds since
// the transfer's measurements began, on a monotonic clock. Raw samples are
// recorded at the moment they were taken, so the file can be replayed into the
// rate core exactly as the core first saw it.
//
//	header      once, first: what was sent, how, and where "t_ns = 0" sits on
//	            the wall clock and on the system's monotonic clock
//	tcp         one reading of the data connection's kernel statistics
//	probe       one echo probe: its round trip, or that it was lost
//	est         the delay estimators' output at that moment
//	ctl         the rate controller's input and decision at that moment
//	            (only when the transfer adapts its own rate)
//	reconnect   the connection was lost and a new one has begun: everything
//	            after it was measured on the new connection, starting from
//	            nothing (new baselines, a new controller). t_ns runs on.
//	end         once, last: totals
package telemetry

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

// FormatVersion is written in the header and bumped when a field changes
// meaning.
const FormatVersion = 3

// Header is the first line of a telemetry file.
type Header struct {
	Type    string `json:"type"` // "header"
	Version int    `json:"version"`
	// Where t_ns = 0 falls. StartMonoNs is the system's CLOCK_MONOTONIC, which
	// other tools on the same machine can read too; zero if unavailable.
	StartUnixNs int64  `json:"start_unix_ns"`
	StartMonoNs int64  `json:"start_mono_ns"`
	Config      Config `json:"config"`
}

// Config records the settings a transfer ran with.
type Config struct {
	RemoteName string `json:"remote_name"`
	Bytes      int64  `json:"bytes"`
	RateCapBps uint64 `json:"rate_cap_bps"`
	Pacing     string `json:"pacing"`
	MSS        int    `json:"mss"`
	// Congestion is the data connection's congestion control algorithm.
	Congestion       string  `json:"congestion,omitempty"`
	SampleIntervalMs float64 `json:"sample_interval_ms"`
	ProbeIntervalMs  float64 `json:"probe_interval_ms"`
	Probing          bool    `json:"probing"`
	BaselineWindowMs float64 `json:"baseline_window_ms"`
	TCPWindowMs      float64 `json:"tcp_window_ms"`
	ProbeWindowMs    float64 `json:"probe_window_ms"`
	// Adaptive says the transfer chose its own rate; RateCapBps is then a
	// ceiling, and the fields below describe the controller.
	Adaptive     bool    `json:"adaptive"`
	BudgetMs     float64 `json:"budget_ms,omitempty"`
	StartRateBps uint64  `json:"start_rate_bps,omitempty"`
	// Crowded is what the controller does while other traffic keeps the
	// queue full: "yield" or "hold".
	Crowded string `json:"crowded,omitempty"`
}

// TCP is one reading of the data connection's statistics.
type TCP struct {
	Type string `json:"type"` // "tcp"
	TNs  int64  `json:"t_ns"`
	// Fresh is false when no acknowledgement arrived since the previous
	// reading: the round-trip values are then stale and the estimator is not
	// given them.
	Fresh        bool   `json:"fresh"`
	RTTUs        int64  `json:"rtt_us"` // the kernel's smoothed round-trip time
	RTTVarUs     int64  `json:"rttvar_us"`
	MinRTTUs     int64  `json:"min_rtt_us"`   // the kernel's own windowed minimum
	DeliveryBps  uint64 `json:"delivery_bps"` // bits per second
	AppLimited   bool   `json:"app_limited"`  // delivery rate was limited by the sender, not the path
	BytesAcked   uint64 `json:"bytes_acked"`
	BytesSent    uint64 `json:"bytes_sent"`
	NotSentBytes uint32 `json:"notsent_bytes"` // written by netload, not yet sent by the kernel
	Unacked      uint32 `json:"unacked"`       // packets in flight
	Cwnd         uint32 `json:"cwnd"`          // congestion window, packets
	Retrans      uint32 `json:"retrans"`       // packets retransmitted so far
}

// Probe is the outcome of one echo probe.
type Probe struct {
	Type  string `json:"type"` // "probe"
	TNs   int64  `json:"t_ns"`
	Seq   uint64 `json:"seq"`
	RTTUs int64  `json:"rtt_us,omitempty"`
	Lost  bool   `json:"lost,omitempty"`
}

// Signal is one estimator's output. Added is null when the estimator has no
// current measurement.
type Signal struct {
	BaselineUs *int64 `json:"baseline_us"`
	CurrentUs  *int64 `json:"current_us"`
	AddedUs    *int64 `json:"added_us"`
}

// Estimate is both estimators' output at one moment.
type Estimate struct {
	Type  string `json:"type"` // "est"
	TNs   int64  `json:"t_ns"`
	TCP   Signal `json:"tcp"`
	Probe Signal `json:"probe"`
}

// Control is the rate controller's input and decision at one moment.
type Control struct {
	Type string `json:"type"` // "ctl"
	TNs  int64  `json:"t_ns"`
	// RateBps is the rate allowed from this moment on.
	RateBps uint64 `json:"rate_bps"`
	State   string `json:"state"` // "startup", "steady" or "holding"
	// Event is set when this tick cut the rate: "cut_delay", "cut_loss" or
	// "backoff" (no measurement for too long); or "rebase" when it decided
	// the path itself had got longer and had the baseline measured afresh.
	Event string `json:"event,omitempty"`
	// Signal is which delay estimate the controller was given: "probe" or
	// "tcp". AddedNs is that estimate (for "tcp", after removing one packet
	// gap), null when there was none; BaseNs is that signal's baseline. The
	// controller's inputs are recorded exactly, in nanoseconds, so that a
	// file can be replayed through the controller decision for decision.
	Signal  string `json:"signal,omitempty"`
	AddedNs *int64 `json:"added_ns"`
	BaseNs  int64  `json:"base_ns,omitempty"`
	// PacketNs is how long one full packet takes at the rate in force, as
	// the controller was told.
	PacketNs int64 `json:"packet_ns,omitempty"`
	// What the connection sent and had acknowledged over the last WindowNs;
	// null until that much history exists.
	SentBps      *uint64 `json:"sent_bps"`
	DeliveredBps *uint64 `json:"delivered_bps"`
	WindowNs     int64   `json:"window_ns,omitempty"`
	Loss         bool    `json:"loss,omitempty"`
	// Why the rate did not climb: the sender was not using what it was
	// allowed (Limited), or there was no recent measurement (Frozen).
	Limited bool `json:"limited,omitempty"`
	Frozen  bool `json:"frozen,omitempty"`
}

// Reconnect marks the start of a new connection after the previous one was
// lost.
type Reconnect struct {
	Type string `json:"type"` // "reconnect"
	TNs  int64  `json:"t_ns"`
	// Attempt counts connections, so the first reconnect is 2.
	Attempt int `json:"attempt"`
	// Offset is where in the file the new connection starts.
	Offset int64 `json:"offset"`
	// LostNs is when the previous connection stopped being measured.
	LostNs int64 `json:"lost_ns"`
	// Why is WhyPathBack if netload itself gave the old connection up; empty
	// if the connection failed.
	Why string `json:"why,omitempty"`
}

// WhyPathBack: the path had gone silent and come back, and the connection
// was still waiting on its retransmission timer.
const WhyPathBack = "path_back"

// End is the last line of a complete telemetry file.
type End struct {
	Type           string `json:"type"` // "end"
	TNs            int64  `json:"t_ns"`
	ProbesSent     uint64 `json:"probes_sent"`
	ProbesReceived uint64 `json:"probes_received"`
	ProbesLost     uint64 `json:"probes_lost"`
	// Rate cuts made by the controller, by cause; absent for a fixed rate.
	Cuts     int `json:"cuts,omitempty"`
	LossCuts int `json:"loss_cuts,omitempty"`
	Backoffs int `json:"backoffs,omitempty"`
	// Times the controller decided the path had changed.
	Rebases int `json:"rebases,omitempty"`
}

// Writer appends records to a telemetry file. It is safe for concurrent use.
// A nil *Writer is valid and discards everything, so callers need not check
// whether telemetry is switched on.
//
// Write never waits for the disk: records are queued and a background
// goroutine encodes and writes them. The code that calls Write is taking
// timing measurements, and a stalled file must not be able to delay it. If
// the file falls so far behind that the queue fills, records are dropped and
// Close reports how many.
type Writer struct {
	queue chan any
	done  chan struct{}

	mu      sync.RWMutex // guards closed, so nothing is sent on a closed queue
	closed  bool
	dropped atomic.Uint64

	// Owned by the background goroutine until done is closed.
	err error
}

// At about 120 records a second, this is over a minute of backlog.
const queueLen = 8192

type flushRequest struct{}

// Create starts a telemetry file at path, replacing any file already there.
func Create(path string) (*Writer, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	return start(f, f), nil
}

// New writes telemetry to w.
func New(w io.Writer) *Writer { return start(w, nil) }

func start(out io.Writer, closer io.Closer) *Writer {
	w := &Writer{queue: make(chan any, queueLen), done: make(chan struct{})}
	go w.run(out, closer)
	return w
}

func (w *Writer) run(out io.Writer, closer io.Closer) {
	defer close(w.done)
	buf := bufio.NewWriterSize(out, 64<<10)
	enc := json.NewEncoder(buf)
	for record := range w.queue {
		if w.err != nil {
			continue // keep draining so writers never block
		}
		if _, flush := record.(flushRequest); flush {
			w.err = buf.Flush()
		} else {
			w.err = enc.Encode(record)
		}
	}
	if w.err == nil {
		w.err = buf.Flush()
	}
	if closer != nil {
		if err := closer.Close(); w.err == nil {
			w.err = err
		}
	}
}

func (w *Writer) enqueue(record any) {
	if w == nil {
		return
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return
	}
	select {
	case w.queue <- record:
	default:
		w.dropped.Add(1)
	}
}

// Write queues one record, to be written as a line of JSON. It never blocks.
func (w *Writer) Write(record any) { w.enqueue(record) }

// Flush asks for queued records to be pushed to the file soon, so that a
// transfer that is killed loses little. It does not wait for that to happen.
func (w *Writer) Flush() { w.enqueue(flushRequest{}) }

// Close writes everything queued, closes the file, and returns the first
// error met, or an error if records had to be dropped. Calling it again
// returns the same result.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.queue)
	}
	w.mu.Unlock()
	<-w.done
	if w.err != nil {
		return w.err
	}
	if n := w.dropped.Load(); n > 0 {
		return fmt.Errorf("%d records were dropped because the file could not keep up", n)
	}
	return nil
}
