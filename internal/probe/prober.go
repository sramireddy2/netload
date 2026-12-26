package probe

import (
	"errors"
	"net"
	"sync"
	"time"
)

const (
	// DefaultInterval is the time between probes: 50 per second, about
	// 37 kbit/s on the wire. The delay estimate is the lowest of the probes
	// in a 200 ms window; ten of them keep that honest on a path whose
	// round trip jitters, where four did not (PLAN.md, "M5 results").
	DefaultInterval = 20 * time.Millisecond
	// A probe unanswered for this long is reported lost. A reply arriving
	// later still counts as received but is not reported twice.
	lossTimeout = time.Second
	// How many sent probes are remembered. Must exceed lossTimeout divided by
	// the shortest interval.
	ringSize    = 1024
	minInterval = time.Millisecond
)

// Result is the outcome of one probe.
type Result struct {
	Seq uint64
	// At is when the outcome became known, on the prober's clock: the reply's
	// arrival, or the moment the probe was given up on.
	At time.Duration
	// Sent is when the probe left.
	Sent time.Duration
	// RTT is the round-trip time. Zero if Lost.
	RTT  time.Duration
	Lost bool
}

// Stats counts a prober's packets.
type Stats struct {
	Sent     uint64 `json:"sent"`
	Received uint64 `json:"received"`
	Lost     uint64 `json:"lost"`
}

// Prober sends probes at a steady interval and reports each one's round trip.
type Prober struct {
	conn     *net.UDPConn
	session  Session
	key      Key
	interval time.Duration
	clock    func() time.Duration
	onResult func(Result)

	mu    sync.Mutex
	ring  [ringSize]sent
	stats Stats

	stop chan struct{}
	wg   sync.WaitGroup
}

type sent struct {
	seq   uint64 // sequence number plus one; zero means the slot is unused
	at    time.Duration
	state probeState
}

type probeState uint8

const (
	pending probeState = iota
	answered
	lost
)

// Start begins probing addr (host:port) with a session issued by its
// responder and the key that session's probes are signed with. clock is a
// monotonic clock; results carry its times. onResult is called for every
// reply and every loss, from the prober's goroutines, one call at a time.
func Start(addr string, session Session, key Key, interval time.Duration,
	clock func() time.Duration, onResult func(Result)) (*Prober, error) {
	if interval <= 0 {
		interval = DefaultInterval
	}
	interval = max(interval, minInterval)
	if clock == nil || onResult == nil {
		return nil, errors.New("probe: a clock and a result handler are required")
	}
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	// A connected socket: the kernel discards datagrams from anyone else.
	conn, err := net.DialUDP("udp", nil, udpAddr)
	if err != nil {
		return nil, err
	}
	p := &Prober{conn: conn, session: session, key: key, interval: interval, clock: clock,
		onResult: onResult, stop: make(chan struct{})}
	p.wg.Add(2)
	go p.sendLoop()
	go p.receiveLoop()
	return p, nil
}

func (p *Prober) sendLoop() {
	defer p.wg.Done()
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	buf := make([]byte, PacketLen)
	// How many probes back to look for one that has timed out.
	lookBack := uint64(lossTimeout/p.interval) + 1
	for seq := uint64(0); ; seq++ {
		now := p.clock()

		p.mu.Lock()
		p.ring[seq%ringSize] = sent{seq: seq + 1, at: now}
		p.stats.Sent++
		if seq >= lookBack {
			old := &p.ring[(seq-lookBack)%ringSize]
			if old.seq == seq-lookBack+1 && old.state == pending {
				old.state = lost
				p.stats.Lost++
				p.onResult(Result{Seq: seq - lookBack, At: now, Sent: old.at, Lost: true})
			}
		}
		p.mu.Unlock()

		packet{kind: kindRequest, session: p.session, seq: seq, clockNs: uint64(now)}.encode(buf, &p.key)
		// A failed send (for example "connection refused" echoed back from an
		// earlier probe) just becomes a lost probe.
		p.conn.Write(buf)

		select {
		case <-p.stop:
			return
		case <-ticker.C:
		}
	}
}

func (p *Prober) receiveLoop() {
	defer p.wg.Done()
	buf := make([]byte, PacketLen+1)
	for {
		n, err := p.conn.Read(buf)
		now := p.clock()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-p.stop:
				return
			case <-time.After(10 * time.Millisecond): // e.g. connection refused: keep trying
			}
			continue
		}
		reply, ok := decode(buf[:n])
		// A reply counts only if it is signed: anyone on the path can see a
		// session ID, and a forged reply would report a round trip that
		// never happened.
		if !ok || reply.kind != kindReply || reply.session != p.session || !p.key.signed(buf[:PacketLen]) {
			continue
		}
		p.mu.Lock()
		slot := &p.ring[reply.seq%ringSize]
		// Trust only our own record of when the probe left, never the
		// timestamp echoed in the packet.
		if slot.seq == reply.seq+1 {
			switch slot.state {
			case pending:
				p.stats.Received++
				p.onResult(Result{Seq: reply.seq, At: now, Sent: slot.at, RTT: max(now-slot.at, 1)})
			case lost:
				// Reported lost, answered after all: correct the counts. The
				// round trip is not reported; it would arrive out of order.
				p.stats.Lost--
				p.stats.Received++
			}
			slot.state = answered // a duplicate reply changes nothing
		}
		p.mu.Unlock()
	}
}

// Stop ends probing and returns the totals. Probes still in flight are
// counted as sent but neither received nor lost.
func (p *Prober) Stop() Stats {
	close(p.stop)
	p.conn.Close()
	p.wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}
