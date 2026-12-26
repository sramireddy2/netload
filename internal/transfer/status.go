package transfer

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// What a transfer tells whoever is watching it: a Status a few times a
// second, and an Event whenever something worth a line of text happens. The
// dashboard is drawn from these and nothing else.

// Phase is what a transfer is doing at the moment.
type Phase string

const (
	PhaseConnecting Phase = "connecting"
	// PhaseChecking: comparing what the receiver already holds with the
	// local file.
	PhaseChecking Phase = "checking"
	PhaseSending  Phase = "sending"
	// PhaseFinishing: everything is sent; the receiver is verifying it.
	PhaseFinishing Phase = "finishing"
	// PhaseReconnecting: the connection was lost and the next try is being
	// waited for.
	PhaseReconnecting Phase = "reconnecting"
)

// Status is one moment of a transfer.
type Status struct {
	Phase Phase
	Name  string // the name on the receiver
	Total int64  // the file's size
	// Offset is how far into the file the sender has got: bytes handed to
	// the connection, plus whatever the receiver already held.
	Offset int64
	// StartedAt is the offset the current connection began at; above zero
	// when it continued a partial file.
	StartedAt int64
	// Attempt counts connections, from 1.
	Attempt int

	// Adaptive says the transfer chooses its own rate; the fields below
	// describe that and are zero otherwise (and until the first reading).
	Adaptive bool
	Budget   time.Duration
	Yield    bool
	// CeilingBps is the rate the user said never to exceed; zero for none.
	CeilingBps uint64
	// RateBps is the rate allowed now, DeliveredBps what was acknowledged
	// lately, both in bits per second.
	RateBps      uint64
	DeliveredBps uint64
	// Added is the delay being added for other traffic, when HasDelay.
	HasDelay bool
	Added    time.Duration
	// Control is the controller's state: "startup", "steady" or "holding";
	// or "silent" while nothing is being acknowledged.
	Control string
	// Limited: the rate is not climbing because the sender is not using
	// what it is allowed (a slow disk, for instance).
	Limited bool

	// While reconnecting: why, when the next try is, and when it gives up.
	Reason  string
	NextTry time.Time
	GiveUp  time.Time
}

// Event is something that happened, in words.
type Event struct {
	At   time.Time
	Text string
	// Routine marks the ordinary small corrections of a healthy transfer,
	// which a sparse display may leave out.
	Routine bool
}

// How often a Status is delivered while nothing else prompts one.
const statusInterval = 250 * time.Millisecond

// reporter collects a transfer's status from the goroutines that know parts
// of it and delivers it, with events, to the callbacks. Callbacks are never
// run concurrently with one another. A nil *reporter does nothing.
type reporter struct {
	onStatus func(Status)
	onEvent  func(Event)

	mu     sync.Mutex
	status Status
	offset atomic.Int64

	deliver sync.Mutex // held while a callback runs
	stop    chan struct{}
	done    chan struct{}
}

func newReporter(onStatus func(Status), onEvent func(Event), first Status) *reporter {
	if onStatus == nil && onEvent == nil {
		return nil
	}
	r := &reporter{onStatus: onStatus, onEvent: onEvent, status: first,
		stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(statusInterval)
		defer ticker.Stop()
		for {
			select {
			case <-r.stop:
				return
			case <-ticker.C:
				r.emit()
			}
		}
	}()
	return r
}

// close delivers a last status and stops the regular ones.
func (r *reporter) close() {
	if r == nil {
		return
	}
	close(r.stop)
	<-r.done
	r.emit()
}

func (r *reporter) emit() {
	if r == nil || r.onStatus == nil {
		return
	}
	r.mu.Lock()
	snapshot := r.status
	r.mu.Unlock()
	snapshot.Offset = r.offset.Load()
	r.deliver.Lock()
	r.onStatus(snapshot)
	r.deliver.Unlock()
}

// update changes the status. Changes are delivered at the next regular
// status; use phase for one that should be seen at once.
func (r *reporter) update(change func(*Status)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	change(&r.status)
	r.mu.Unlock()
}

// phase changes what the transfer is doing and says so immediately.
func (r *reporter) phase(p Phase, change func(*Status)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.status.Phase = p
	if change != nil {
		change(&r.status)
	}
	r.mu.Unlock()
	r.emit()
}

// setOffset is called for every chunk, so it takes no lock.
func (r *reporter) setOffset(offset int64) {
	if r != nil {
		r.offset.Store(offset)
	}
}

func (r *reporter) event(routine bool, format string, args ...any) {
	if r == nil || r.onEvent == nil {
		return
	}
	e := Event{At: time.Now(), Text: fmt.Sprintf(format, args...), Routine: routine}
	r.deliver.Lock()
	r.onEvent(e)
	r.deliver.Unlock()
}

// FormatRate writes a rate in bits per second the way link speeds are
// quoted: "18.3 Mbit/s".
func FormatRate(bps uint64) string {
	switch v := float64(bps); {
	case v >= 1e9:
		return fmt.Sprintf("%.2f Gbit/s", v/1e9)
	case v >= 1e6:
		return fmt.Sprintf("%.1f Mbit/s", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.0f kbit/s", v/1e3)
	default:
		return fmt.Sprintf("%.0f bit/s", v)
	}
}

// FormatBytes writes a size with a decimal unit: "1.52 GB".
func FormatBytes(n int64) string {
	switch v := float64(n); {
	case v >= 1e9:
		return fmt.Sprintf("%.2f GB", v/1e9)
	case v >= 1e6:
		return fmt.Sprintf("%.1f MB", v/1e6)
	case v >= 1e3:
		return fmt.Sprintf("%.0f kB", v/1e3)
	default:
		return fmt.Sprintf("%d B", n)
	}
}
