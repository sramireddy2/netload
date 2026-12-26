package transfer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"netload/core"
	"netload/internal/probe"
	"netload/internal/secure"
	"netload/internal/telemetry"
	"netload/internal/wire"
)

// SendOptions describes one upload.
type SendOptions struct {
	Addr string // receiver's host:port
	// Token is the secret the receiver also holds: the user's token for a
	// standing receiver, or the one-time secret of a receiver started over
	// SSH. It is used to prove each end to the other and is never sent.
	Token      string
	LocalPath  string
	RemoteName string // name to store under, relative to the receiver's root

	// Congestion asks the kernel for a congestion control algorithm on the
	// data connection ("bbr", "cubic", ...). Empty leaves the system's
	// choice alone. An algorithm the kernel will not give is an error.
	Congestion string

	// RateBps is a rate in bits per second, counting bytes written to the
	// socket (file data plus frame headers). With a fixed rate it is the rate
	// to hold, and zero means no limit. With Adaptive it is a ceiling the
	// controller never goes above, and zero means no ceiling.
	RateBps uint64
	// Adaptive makes the transfer choose its own rate, as fast as it can go
	// while the delay it adds for other traffic stays near Budget.
	Adaptive bool
	// Budget is the added delay to aim for; zero uses DefaultBudget.
	Budget time.Duration
	// YieldWhenCrowded chooses what an adaptive transfer does while other
	// traffic keeps the path's queue full. False (the default) holds the
	// rate it had when cutting stopped helping: it keeps a share of the link
	// and is back to speed within seconds of the other traffic stopping.
	// True yields: it slows right down, adding nothing to a queue it cannot
	// empty, and takes longer to come back.
	YieldWhenCrowded bool
	Pacing           Pacing
	// BucketDepth is the token bucket's burst allowance; zero uses the default.
	BucketDepth time.Duration

	// NoResume sends the whole file even if the receiver already holds the
	// beginning of it from an interrupted transfer.
	NoResume bool
	// RetryFor is how long a lost connection is retried. Once the receiver
	// has accepted the transfer, a connection that fails is replaced and the
	// transfer continues where the receiver's copy ends, until this long has
	// passed without the receiver's copy growing. Zero does not retry.
	// Failures that trying again cannot cure (a bad token, a refused name, a
	// file that fails verification) are never retried, and neither is a
	// first connection that cannot be made.
	RetryFor time.Duration
	// StallTimeout is how long the connection may go without any data being
	// acknowledged before it is given up as lost; zero uses
	// DefaultStallTimeout.
	StallTimeout time.Duration

	// OnStatus, if set, is called a few times a second, and at once when the
	// transfer moves to another phase, with where the transfer stands.
	// OnEvent is called with each thing worth a line of text. Neither is
	// called concurrently with itself or the other; both must return
	// promptly.
	OnStatus func(Status)
	OnEvent  func(Event)

	// Measure tunes what is measured about the path while sending.
	Measure MeasureOptions
}

// SendResult summarises a finished upload.
type SendResult struct {
	RemoteName string  `json:"remote_name"`
	Bytes      int64   `json:"bytes"`
	Seconds    float64 `json:"seconds"`
	// RateBps is the achieved rate in file bits per second, measured from the
	// first data byte to the receiver's confirmation, counting only the
	// bytes the receiver did not already hold.
	RateBps    float64 `json:"rate_bps"`
	RateCapBps uint64  `json:"rate_cap_bps"`
	Adaptive   bool    `json:"adaptive"`
	Pacing     Pacing  `json:"pacing"`
	MSS        int     `json:"mss"`
	// Congestion is the congestion control algorithm the data connection
	// ran, as the kernel reports it; empty where it cannot be read.
	Congestion string `json:"congestion,omitempty"`
	SHA256     string `json:"sha256"`
	// ResumedFrom is how much of the file the receiver already held when
	// this upload began; those bytes were checked, not sent.
	ResumedFrom int64 `json:"resumed_from,omitempty"`
	// Connections is how many connections the upload used: one, plus one
	// for every time it had to reconnect.
	Connections int `json:"connections"`
	// FileBytesSent counts the file bytes handed to a connection, repeats
	// included: anything above Bytes less ResumedFrom was in flight when a
	// connection was lost, and was sent again.
	FileBytesSent int64 `json:"file_bytes_sent"`
	// Delay is the delay the transfer measured being added on its path.
	Delay *DelaySummary `json:"delay,omitempty"`
	// Control describes how the rate was steered; absent for a fixed rate.
	Control *ControlSummary `json:"control,omitempty"`
	// Warning reports a problem that did not stop the file arriving intact,
	// such as a telemetry file that could not be written in full.
	Warning string `json:"warning,omitempty"`
}

const (
	dialTimeout = 10 * time.Second
	// A connection being re-made is given less time: the next try is soon.
	redialTimeout = 5 * time.Second
	// How long to wait for the receiver's verdict after the last byte is written.
	resultTimeout = 2 * time.Minute

	// DefaultStallTimeout is how long a connection may go without any data
	// being acknowledged before it is treated as lost.
	DefaultStallTimeout = 30 * time.Second

	// A lost connection is retried after this long, then twice as long each
	// time, up to retryMaxWait. A try costs one small packet.
	retryFirstWait = 500 * time.Millisecond
	retryMaxWait   = 3 * time.Second
)

// The sender keeps its running hash at every multiple of this many bytes, so
// that when it reconnects it can check the receiver's copy against its own
// without reading the file from the start again. It must be a multiple of
// the chunk size. (A variable so that tests can use small files.)
var hashMarkEvery int64 = 64 << 20

// permanentError marks a failure that trying again cannot cure.
type permanentError struct{ error }

func (e *permanentError) Unwrap() error { return e.error }

func permanent(err error) error { return &permanentError{err} }

// retryable reports whether a failed connection is worth replacing. What
// the receiver refused stays refused, except being busy; what went wrong
// with the local file stays wrong; anything else is the network.
// errPathBack: the connection was closed on purpose, to be replaced.
var errPathBack = errors.New("the path came back before the connection noticed")

func retryable(err error) bool {
	var remote *wire.RemoteError
	if errors.As(err, &remote) {
		return remote.Code == wire.CodeBusy
	}
	var perm *permanentError
	return !errors.As(err, &perm)
}

// hashMarks remembers the running SHA-256 of a file at regular offsets.
type hashMarks struct {
	states map[int64][]byte // states[i] is the hash of the first i*hashMarkEvery bytes
}

// note records the running hash at offset, if offset is a mark.
func (m *hashMarks) note(offset int64, h hash.Hash) {
	if offset%hashMarkEvery != 0 {
		return
	}
	if state, err := h.(encoding.BinaryMarshaler).MarshalBinary(); err == nil {
		if m.states == nil {
			m.states = map[int64][]byte{}
		}
		m.states[offset/hashMarkEvery] = state
	}
}

// before returns the running hash at the last mark at or before offset, and
// where that mark is; a new hash at zero if there is none.
func (m *hashMarks) before(offset int64) (hash.Hash, int64) {
	h := sha256.New()
	for i := offset / hashMarkEvery; i > 0 && len(m.states) > 0; i-- {
		state, ok := m.states[i]
		if !ok {
			continue
		}
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err == nil {
			return h, i * hashMarkEvery
		}
		h.Reset()
	}
	return h, 0
}

// sendRun is one upload, across however many connections it takes.
type sendRun struct {
	opts SendOptions
	file *os.File
	size int64
	log  *telemetry.Writer
	id   string // identifies this run to the receiver when it reconnects

	report *reporter
	marks  hashMarks
	mon    *monitor // the latest connection's, running or paused

	accepted    bool  // the receiver has accepted the transfer at least once
	connections int   // connections on which it was accepted
	lastStart   int64 // offset the latest connection started at; -1 before the first
	grew        bool  // the latest connection found the receiver's copy longer than the one before did
	resumedFrom int64
	fileSent    int64
	firstData   time.Time
	mss         int
	congestion  string
	sha256      string
}

// Send uploads one file and returns once the receiver has verified it.
func Send(opts SendOptions) (*SendResult, error) {
	if err := ValidateName(opts.RemoteName); err != nil {
		return nil, fmt.Errorf("remote name %q: %w", opts.RemoteName, err)
	}
	if opts.Pacing == "" {
		opts.Pacing = DefaultPacing
	}
	if opts.BucketDepth <= 0 {
		opts.BucketDepth = DefaultBucketDepth
	}
	if opts.Budget <= 0 {
		opts.Budget = DefaultBudget
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = DefaultStallTimeout
	}

	file, err := os.Open(opts.LocalPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", opts.LocalPath)
	}
	run := &sendRun{opts: opts, file: file, size: info.Size(), lastStart: -1}

	// Open the telemetry file before connecting, so a bad path is reported
	// before anything is created on the receiver.
	if opts.Measure.TelemetryPath != "" {
		if run.log, err = telemetry.Create(opts.Measure.TelemetryPath); err != nil {
			return nil, fmt.Errorf("telemetry file: %w", err)
		}
		defer run.log.Close()
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, err
	}
	run.id = hex.EncodeToString(id[:])

	run.report = newReporter(opts.OnStatus, opts.OnEvent, Status{
		Phase: PhaseConnecting, Name: opts.RemoteName, Total: run.size, Attempt: 1,
		Adaptive: opts.Adaptive, Budget: opts.Budget, Yield: opts.YieldWhenCrowded,
		CeilingBps: opts.RateBps,
	})
	defer run.report.close()
	defer func() { run.mon.finish() }()

	// The clock that decides when to give up starts at the first failure
	// and starts again whenever a new connection finds that the receiver's
	// copy has grown.
	var giveUp time.Time
	failures := 0
	for attempt := 1; ; attempt++ {
		err := run.connect(attempt)
		if err == nil {
			break
		}
		// Did the connection fail, or did the monitor close it because the
		// path had come back without it (pathwatch.go)?
		pathBack := run.mon.takePathBack() && retryable(err)
		if pathBack {
			err = errPathBack
		}
		if !run.accepted || opts.RetryFor <= 0 || !retryable(err) {
			return nil, err
		}
		now := time.Now()
		if run.grew || giveUp.IsZero() {
			giveUp, failures = now.Add(opts.RetryFor), 0
		}
		run.grew = false
		if !now.Before(giveUp) {
			return nil, fmt.Errorf("gave up after %v without the receiver's copy growing: %w", opts.RetryFor, err)
		}
		failures++
		wait := min(retryFirstWait<<min(failures-1, 8), retryMaxWait)
		switch {
		case pathBack:
			// The path is known to work: no reason to wait.
			wait = 0
			run.report.event(false, "the path is back: replacing the connection that was still waiting")
		case failures == 1:
			run.report.event(false, "connection lost: %v", err)
		}
		run.report.phase(PhaseReconnecting, func(s *Status) {
			s.Attempt = attempt + 1
			s.Reason, s.NextTry, s.GiveUp = err.Error(), now.Add(wait), giveUp
			s.RateBps, s.DeliveredBps, s.HasDelay, s.Control = 0, 0, false, ""
		})
		time.Sleep(wait)
	}

	elapsed := time.Since(run.firstData).Seconds()
	delay, control, telemetryErr := run.mon.finish()
	res := &SendResult{
		RemoteName:    opts.RemoteName,
		Bytes:         run.size,
		Seconds:       elapsed,
		RateCapBps:    opts.RateBps,
		Adaptive:      opts.Adaptive,
		Pacing:        opts.Pacing,
		MSS:           run.mss,
		Congestion:    run.congestion,
		SHA256:        run.sha256,
		ResumedFrom:   run.resumedFrom,
		Connections:   run.connections,
		FileBytesSent: run.fileSent,
		Delay:         delay,
		Control:       control,
	}
	if telemetryErr != nil {
		res.Warning = fmt.Sprintf("telemetry file is incomplete: %v", telemetryErr)
	}
	if elapsed > 0 {
		res.RateBps = float64(run.size-run.resumedFrom) * 8 / elapsed
	}
	return res, nil
}

// checkPrefix compares what the receiver says it holds with the local file.
// It returns the offset to send from, which is the receiver's if the local
// file begins with exactly those bytes and zero otherwise, and the running
// hash of the file up to that offset.
func (r *sendRun) checkPrefix(accept wire.Accept) (int64, hash.Hash, error) {
	if accept.Offset == 0 {
		return 0, sha256.New(), nil
	}
	r.report.phase(PhaseChecking, nil)
	h, from := r.marks.before(accept.Offset)
	n, err := io.Copy(h, io.NewSectionReader(r.file, from, accept.Offset-from))
	if err != nil {
		return 0, nil, permanent(err)
	}
	if from+n == accept.Offset && strings.EqualFold(hex.EncodeToString(h.Sum(nil)), accept.PrefixSHA256) {
		return accept.Offset, h, nil
	}
	// The two files differ, so nothing remembered about either is worth
	// keeping.
	r.marks = hashMarks{}
	r.report.event(false, "the receiver's %s do not match this file: sending it all again", FormatBytes(accept.Offset))
	return 0, sha256.New(), nil
}

// connect makes one connection and sends as much of the file as it will
// carry: all that the receiver lacks, if nothing goes wrong.
func (r *sendRun) connect(attempt int) error {
	opts := r.opts
	timeout := dialTimeout
	if attempt > 1 {
		timeout = redialTimeout
	}
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.Dial("tcp", opts.Addr)
	if err != nil {
		return err
	}
	defer raw.Close()
	tcp := raw.(*net.TCPConn)
	_ = setUserTimeout(tcp, opts.StallTimeout) // without it, the write deadline alone notices a stall
	if opts.Congestion != "" {
		if err := setCongestion(tcp, opts.Congestion); err != nil {
			return permanent(fmt.Errorf("congestion control %q: %w", opts.Congestion, err))
		}
	}
	r.congestion = congestion(tcp)

	// Encrypt, and prove to each other that both ends hold the secret,
	// before a word about the file is said. Everything is written to and
	// read from conn; tcp is kept for what only the socket knows: its
	// statistics, its pacing, its timeouts.
	conn, err := secure.Client(tcp, []byte(opts.Token), timeout)
	switch {
	case errors.Is(err, secure.ErrRefused), errors.Is(err, secure.ErrImpostor):
		return permanent(err)
	case err != nil:
		return err
	}
	frames := wire.NewReader(conn)

	// Handshake. A receiver that holds part of the file reads all of it
	// before answering.
	wait := handshakeTimeout
	if !opts.NoResume {
		wait = max(wait, hashAllowance(r.size))
	}
	conn.SetDeadline(time.Now().Add(wait))
	hello := wire.Hello{Version: wire.Version, Name: opts.RemoteName, Size: r.size,
		Resume: !opts.NoResume, Transfer: r.id}
	if err := wire.WriteControl(conn, wire.TypeHello, hello); err != nil {
		return fmt.Errorf("sending HELLO: %w", err)
	}
	frame, err := frames.Next()
	if err != nil {
		return fmt.Errorf("waiting for ACCEPT: %w", err)
	}
	var accept wire.Accept
	if err := frame.Control(wire.TypeAccept, &accept); err != nil {
		return err
	}
	if accept.Offset < 0 || accept.Offset > r.size || (accept.Offset > 0 && (opts.NoResume || accept.PrefixSHA256 == "")) {
		return permanent(fmt.Errorf("receiver offered to resume at offset %d of %d, which makes no sense", accept.Offset, r.size))
	}
	r.accepted = true
	r.connections++

	offset, digest, err := r.checkPrefix(accept)
	if err != nil {
		return err
	}
	conn.SetDeadline(time.Now().Add(handshakeTimeout))
	if err := wire.WriteControl(conn, wire.TypeStart, wire.Start{Offset: offset}); err != nil {
		return fmt.Errorf("sending START: %w", err)
	}
	conn.SetDeadline(time.Time{})

	if r.lastStart < 0 {
		r.resumedFrom = offset
		if offset > 0 {
			r.report.event(false, "the receiver already has %s: sending the rest", FormatBytes(offset))
		}
	} else {
		r.grew = offset > r.lastStart
		r.report.event(false, "reconnected: continuing from %s", FormatBytes(offset))
	}
	r.lastStart = offset

	// With a fixed rate the pacer holds RateBps. When adapting, the pacer
	// starts at the controller's opening rate and the monitor moves it. Each
	// connection gets a new controller: a connection is usually lost because
	// the path changed, and what was learned about the old path is no guide
	// to the new one.
	paceBps := opts.RateBps
	var steer *steering
	if opts.Adaptive {
		cfg := core.ControlConfig{Budget: opts.Budget, YieldWhenCrowded: opts.YieldWhenCrowded}
		if opts.RateBps > 0 {
			cfg.MaxRate = max(opts.RateBps/8, 1)
		}
		ctl, err := core.NewController(cfg)
		if err != nil {
			return permanent(err)
		}
		steer = &steering{ctl: ctl, cfg: cfg, budget: opts.Budget, yield: opts.YieldWhenCrowded,
			rate: ctl.Rate(), peak: ctl.Rate(), report: r.report}
		paceBps = steer.rate * 8
	}
	out, err := newPacedWriter(conn, tcp, paceBps, opts.Pacing, opts.BucketDepth)
	if err != nil {
		if steer != nil {
			steer.ctl.Close()
		}
		return permanent(err)
	}
	defer out.Close()
	out.stall = opts.StallTimeout
	r.mss = int(out.quantum)

	config := telemetry.Config{
		RemoteName: opts.RemoteName, Bytes: r.size, RateCapBps: opts.RateBps,
		Pacing: string(opts.Pacing), MSS: int(out.quantum), Adaptive: opts.Adaptive,
	}
	if steer != nil {
		steer.mss, steer.setRate = int(out.quantum), out.SetRate
		config.BudgetMs, config.StartRateBps = ms(opts.Budget), paceBps
		config.Crowded = "hold"
		if opts.YieldWhenCrowded {
			config.Crowded = "yield"
		}
	}
	config.Congestion = r.congestion
	mon, err := startMonitor(tcp, opts.Measure, r.log, accept, probe.Key(conn.ProbeKey), config, steer, r.mon, attempt, offset)
	if err != nil {
		if steer != nil {
			steer.ctl.Close()
		}
		return permanent(fmt.Errorf("starting measurement: %w", err))
	}
	r.mon = mon
	defer mon.pause()

	// If a write fails, the receiver may have said why before closing.
	explain := func(writeErr error) error {
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if frame, err := frames.Next(); err == nil && frame.Type == wire.TypeError {
			var discard struct{}
			return frame.Control(wire.TypeAccept, &discard) // yields the *wire.RemoteError
		}
		return fmt.Errorf("sending data: %w", writeErr)
	}

	// Data: read a chunk, frame it, hand it to the pacer. Chunks end on
	// multiples of the chunk size wherever the connection started, so that
	// the hash marks fall between chunks.
	if r.firstData.IsZero() {
		r.firstData = time.Now()
	}
	r.report.setOffset(offset)
	r.report.phase(PhaseSending, func(s *Status) {
		s.Attempt, s.StartedAt = attempt, offset
		s.Reason, s.NextTry, s.GiveUp = "", time.Time{}, time.Time{}
		if steer != nil {
			s.RateBps, s.Control = paceBps, core.ControlStartup.String()
		} else {
			s.RateBps = opts.RateBps
		}
	})
	if _, err := r.file.Seek(offset, io.SeekStart); err != nil {
		return permanent(err)
	}
	chunk := make([]byte, wire.DataChunk)
	frameBuf := make([]byte, 0, wire.HeaderLen+8+wire.DataChunk)
	for offset < r.size {
		r.marks.note(offset, digest)
		n := int(min(wire.DataChunk-offset%wire.DataChunk, r.size-offset))
		if _, err := io.ReadFull(r.file, chunk[:n]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return permanent(fmt.Errorf("%s shrank while it was being sent", opts.LocalPath))
			}
			return permanent(err)
		}
		digest.Write(chunk[:n])
		frameBuf = wire.AppendData(frameBuf[:0], uint64(offset), chunk[:n])
		if _, err := out.Write(frameBuf); err != nil {
			return explain(err)
		}
		offset += int64(n)
		r.fileSent += int64(n)
		r.report.setOffset(offset)
	}

	sum := hex.EncodeToString(digest.Sum(nil))
	if err := wire.WriteControl(out, wire.TypeDone, wire.Done{Size: r.size, SHA256: sum}); err != nil {
		return explain(err)
	}
	if err := out.Flush(); err != nil {
		return explain(err)
	}

	// Verdict.
	r.report.phase(PhaseFinishing, nil)
	conn.SetReadDeadline(time.Now().Add(resultTimeout))
	frame, err = frames.Next()
	if err != nil {
		return fmt.Errorf("waiting for the receiver's verdict: %w", err)
	}
	var result wire.Result
	if err := frame.Control(wire.TypeResult, &result); err != nil {
		return err
	}
	if !result.OK {
		return permanent(fmt.Errorf("receiver rejected the file: %s", result.Message))
	}
	r.sha256 = sum
	// Tell the receiver the verdict was heard, so that it need not keep
	// the answer ready in case this sender comes back to ask. If this is
	// lost, nothing is: the file is there either way.
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if wire.WriteControl(conn, wire.TypeBye, wire.Bye{}) == nil {
		conn.Close()
	}
	return nil
}

// Reach reports whether a receiver holding token answers at addr: it
// connects, encrypts, proves the secret both ways and hangs up. Nothing
// about any file is said.
func Reach(addr, token string, timeout time.Duration) error {
	conn, hangUp, err := reach(addr, token, timeout)
	if err != nil {
		return err
	}
	defer hangUp()
	return conn.Close()
}

// Abandon tells a receiver that was started for this sender alone that the
// sender has given up and will not be back, so that it need not wait. It is
// a courtesy: a receiver that never hears it gives up by itself, later.
func Abandon(addr, token, why string, timeout time.Duration) error {
	conn, hangUp, err := reach(addr, token, timeout)
	if err != nil {
		return err
	}
	defer hangUp()
	conn.SetDeadline(time.Now().Add(timeout))
	if err := wire.WriteControl(conn, wire.TypeError, wire.Error{Message: why, Code: wire.CodeAbandon}); err != nil {
		return err
	}
	return conn.Close()
}

func reach(addr, token string, timeout time.Duration) (*secure.Conn, func(), error) {
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	conn, err := secure.Client(raw, []byte(token), timeout)
	if err != nil {
		raw.Close()
		return nil, nil, err
	}
	return conn, func() { raw.Close() }, nil
}

// CheckCongestion reports whether this machine's kernel will give a
// connection the named congestion control algorithm, without connecting to
// anything.
func CheckCongestion(name string) error {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil // cannot tell here; the connection itself will say
	}
	defer l.Close()
	raw, err := l.(*net.TCPListener).SyscallConn()
	if err != nil {
		return nil
	}
	return setCongestionOn(raw, name)
}
