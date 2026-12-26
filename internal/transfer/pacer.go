package transfer

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"netload/core"
	"netload/internal/secure"
)

// Pacing selects how the sender holds itself to its rate.
type Pacing string

const (
	// PacingUser: the token bucket decides, and the sender sleeps between
	// small writes. A late wake-up shows up on the wire as a catch-up burst.
	PacingUser Pacing = "user"
	// PacingKernel: the kernel spaces individual packets
	// (SO_MAX_PACING_RATE). The sender writes freely and the socket buffer
	// holds whatever has not been sent yet.
	PacingKernel Pacing = "kernel"
	// PacingBoth: the token bucket meters what is handed to the kernel, and
	// the kernel, allowed slightly more than that rate, smooths each hand-off
	// into evenly spaced packets.
	PacingBoth Pacing = "both"
)

// DefaultPacing is user pacing. On the bench the three modes were
// indistinguishable (PLAN.md, "M2 results"), so the default is the one with
// no kernel dependency and a single rate to manage.
const DefaultPacing = PacingUser

func ParsePacing(s string) (Pacing, error) {
	switch p := Pacing(strings.ToLower(s)); p {
	case PacingUser, PacingKernel, PacingBoth:
		return p, nil
	}
	return "", fmt.Errorf("unknown pacing mode %q (want user, kernel or both)", s)
}

const (
	defaultMSS = 1448

	// DefaultBucketDepth bounds the largest burst: how much traffic may be
	// sent at once to catch up after a late wake-up. Too small and late
	// timers cost throughput; too large and bursts add latency for others.
	DefaultBucketDepth = 5 * time.Millisecond

	// In PacingBoth the kernel is allowed this much more than the bucket's
	// rate, so it smooths bursts without becoming the limit itself.
	kernelHeadroom = 1.2

	// Never sleep for less than this: shorter sleeps mostly measure timer
	// overhead. At high rates each wake-up then sends several packets.
	minSleep = 250 * time.Microsecond
	// Never sleep for more than this in one go.
	maxSleep = 100 * time.Millisecond
)

// pacedWriter writes to a connection no faster than its token bucket allows,
// in whole packets.
//
// Frames are appended to a buffer and the buffer is drained in multiples of
// the packet payload size, regardless of where frames begin and end. Only
// Flush sends a final short packet.
//
// The connection is encrypted, and encryption adds a few bytes to every
// write. The bucket counts bytes as they go on the wire, and each write is
// made that much shorter, so that what it becomes on the wire is still a
// whole number of packets and never a full packet with a sliver behind it.
type pacedWriter struct {
	conn net.Conn     // what is written to: the encrypted connection
	tcp  *net.TCPConn // the socket underneath, for its options
	// What encryption adds: recordExtra bytes for every recordPlain bytes
	// written, or part thereof. Zero for a plain connection.
	recordPlain, recordExtra uint64

	mode    Pacing
	depth   time.Duration
	quantum uint64
	buf     []byte
	epoch   time.Time
	// stall, if set, is how long one write may wait for room in the socket
	// buffer: longer means nothing is getting through, and the write fails.
	stall time.Duration
	armed time.Time

	mu     sync.Mutex        // guards bucket calls: SetRate comes from another goroutine
	bucket *core.TokenBucket // nil: write straight through
}

// newPacedWriter sets up pacing for what is written to conn, which is tcp
// itself or an encrypted connection on top of it. rateBps is in bits per
// second on the wire; zero means unlimited.
func newPacedWriter(conn net.Conn, tcp *net.TCPConn, rateBps uint64, mode Pacing, depth time.Duration) (*pacedWriter, error) {
	w := &pacedWriter{conn: conn, tcp: tcp, mode: mode, depth: depth,
		quantum: uint64(tcpMSS(tcp)), epoch: time.Now()}
	if _, encrypted := conn.(*secure.Conn); encrypted {
		w.recordPlain, w.recordExtra = secure.MaxPlaintext, secure.RecordOverhead
	}
	if rateBps == 0 {
		return w, nil
	}
	bytesPerSec := max(rateBps/8, 1)

	switch mode {
	case PacingKernel:
		if err := setMaxPacingRate(tcp, bytesPerSec); err != nil {
			return nil, fmt.Errorf("setting kernel pacing rate: %w", err)
		}
		return w, nil
	case PacingBoth:
		if err := setMaxPacingRate(tcp, uint64(float64(bytesPerSec)*kernelHeadroom)); err != nil {
			return nil, fmt.Errorf("setting kernel pacing rate: %w", err)
		}
	case PacingUser:
	default:
		return nil, fmt.Errorf("unknown pacing mode %q", mode)
	}

	bucket, err := core.NewTokenBucket(bytesPerSec, w.depthAt(bytesPerSec), 0)
	if err != nil {
		return nil, err
	}
	w.bucket = bucket
	return w, nil
}

// depthAt is the bucket depth to use at a rate. The bucket must hold more
// than the one packet a wake-up sends, or every late wake-up loses the tokens
// it overslept and the rate falls short. This matters at low rates and with
// huge packets (loopback's MSS is 64 KB); at ordinary rates the configured
// depth is already larger.
func (w *pacedWriter) depthAt(bytesPerSec uint64) time.Duration {
	twoPackets := time.Duration(2 * float64(w.quantum) / float64(bytesPerSec) * float64(time.Second))
	return max(w.depth, twoPackets)
}

// SetRate changes the rate, in bits per second, while the transfer runs. It
// may be called from another goroutine. A writer created without a rate
// stays unlimited.
func (w *pacedWriter) SetRate(rateBps uint64) error {
	bytesPerSec := max(rateBps/8, 1)
	w.mu.Lock()
	if w.bucket != nil {
		w.bucket.SetDepth(w.depthAt(bytesPerSec))
		w.bucket.SetRate(bytesPerSec, w.now())
	}
	w.mu.Unlock()
	switch w.mode {
	case PacingKernel:
		return setMaxPacingRate(w.tcp, bytesPerSec)
	case PacingBoth:
		return setMaxPacingRate(w.tcp, uint64(float64(bytesPerSec)*kernelHeadroom))
	}
	return nil
}

func (w *pacedWriter) now() uint64 { return uint64(time.Since(w.epoch)) }

// arm renews the write deadline. A write only blocks while the socket
// buffer is full, and the buffer only stays full while nothing is being
// acknowledged. Renewing costs a system call, so it is done at most once a
// second and the deadline is set that much further out.
func (w *pacedWriter) arm() {
	if w.stall <= 0 {
		return
	}
	if now := time.Now(); now.Sub(w.armed) >= time.Second {
		w.armed = now
		w.conn.SetWriteDeadline(now.Add(w.stall + time.Second))
	}
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	if w.bucket == nil {
		w.arm()
		return w.conn.Write(p)
	}
	w.buf = append(w.buf, p...)
	if err := w.drain(false); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush sends everything buffered, including a final short packet.
func (w *pacedWriter) Flush() error {
	if w.bucket == nil {
		return nil
	}
	return w.drain(true)
}

// onWire is how many bytes n written bytes become once encrypted.
func (w *pacedWriter) onWire(n uint64) uint64 {
	if w.recordExtra == 0 || n == 0 {
		return n
	}
	return n + (n+w.recordPlain-1)/w.recordPlain*w.recordExtra
}

// fitting is the most that can be written and take up no more than wire
// bytes once encrypted.
func (w *pacedWriter) fitting(wire uint64) uint64 {
	if w.recordExtra == 0 {
		return wire
	}
	record := w.recordPlain + w.recordExtra
	n := wire / record * w.recordPlain
	if rest := wire % record; rest > w.recordExtra {
		n += rest - w.recordExtra
	}
	return n
}

func (w *pacedWriter) drain(everything bool) error {
	sent := 0
	defer func() {
		// Move what is left to the front so the buffer does not grow.
		w.buf = w.buf[:copy(w.buf, w.buf[sent:])]
	}()
	for {
		pending := uint64(len(w.buf) - sent)
		// From here on the sums are in bytes on the wire.
		want := w.onWire(pending)
		if pending == 0 || (!everything && want < w.quantum) {
			return nil
		}
		if !everything {
			want -= want % w.quantum
		}
		w.mu.Lock()
		granted, wait := w.bucket.Take(w.now(), want, w.quantum)
		w.mu.Unlock()
		if granted == 0 {
			time.Sleep(min(max(wait, minSleep), maxSleep))
			continue
		}
		n := int(min(max(w.fitting(granted), 1), pending))
		w.arm()
		if _, err := w.conn.Write(w.buf[sent : sent+n]); err != nil {
			return err
		}
		sent += n
	}
}

func (w *pacedWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.bucket != nil {
		w.bucket.Close()
		w.bucket = nil
	}
}

// ParseRate reads a rate such as "16mbit", "500kbit" or "2.5gbit" and returns
// bits per second. Units are decimal, as link speeds are quoted. A bare
// number is bits per second.
func ParseRate(s string) (uint64, error) {
	text := strings.ToLower(strings.TrimSpace(s))
	multiplier := 1.0
	for _, unit := range []struct {
		suffix string
		scale  float64
	}{{"gbit", 1e9}, {"mbit", 1e6}, {"kbit", 1e3}, {"bit", 1}} {
		if strings.HasSuffix(text, unit.suffix) {
			text = strings.TrimSpace(strings.TrimSuffix(text, unit.suffix))
			multiplier = unit.scale
			break
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value != value || value < 0 {
		return 0, fmt.Errorf("rate %q: expected a number with an optional unit, such as 16mbit, 500kbit or 1gbit", s)
	}
	bits := value * multiplier
	if bits < 1 {
		return 0, fmt.Errorf("rate %q: must be at least 1 bit per second (omit the flag for no limit)", s)
	}
	if bits > 1e13 {
		return 0, fmt.Errorf("rate %q: too large", s)
	}
	return uint64(bits), nil
}
