package probe

import (
	"net"
	"sync"
	"testing"
	"time"
)

// Two transfers' keys.
var (
	testKey  = Key{1, 2, 3, 4, 5, 6, 7, 8}
	otherKey = Key{9, 9, 9}
)

// startResponder runs a responder on a free loopback port.
func startResponder(t *testing.T) *Responder {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := NewResponder(conn)
	go r.Serve()
	t.Cleanup(func() { r.Close() })
	return r
}

func addrOf(r *Responder) string { return r.conn.LocalAddr().String() }

// collector gathers a prober's results.
type collector struct {
	mu      sync.Mutex
	results []Result
}

func (c *collector) add(r Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results = append(c.results, r)
}

func (c *collector) snapshot() []Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Result(nil), c.results...)
}

func clockFrom(start time.Time) func() time.Duration {
	return func() time.Duration { return time.Since(start) }
}

// rawExchange sends one datagram to the responder and reports the reply, or
// nil if none arrives.
func rawExchange(t *testing.T, r *Responder, payload []byte) []byte {
	t.Helper()
	conn, err := net.Dial("udp", addrOf(r))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		return nil
	}
	return buf[:n]
}

// request is a probe for session id, signed with testKey.
func request(id Session, seq uint64) []byte {
	return requestSigned(id, seq, &testKey)
}

func requestSigned(id Session, seq uint64, key *Key) []byte {
	buf := make([]byte, PacketLen)
	packet{kind: kindRequest, session: id, seq: seq, clockNs: 42}.encode(buf, key)
	return buf
}

func TestPacketRoundTrip(t *testing.T) {
	id, err := NewSession()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, PacketLen)
	want := packet{kind: kindReply, session: id, seq: 1<<40 + 7, clockNs: 123456789}
	want.encode(buf, &testKey)
	got, ok := decode(buf)
	if !ok || got != want {
		t.Fatalf("decode(encode(p)) = %+v, %v; want %+v", got, ok, want)
	}
	if !testKey.signed(buf) {
		t.Fatal("an encoded packet does not carry its key's signature")
	}
	if otherKey.signed(buf) {
		t.Fatal("a packet passes as signed by a key that did not sign it")
	}
	// Every byte the signature covers matters, and so does the signature.
	for i := 0; i < PacketLen; i++ {
		buf[i] ^= 0x40
		if testKey.signed(buf) {
			t.Fatalf("still signed after byte %d changed", i)
		}
		buf[i] ^= 0x40
	}

	parsed, err := ParseSession(id.String())
	if err != nil || parsed != id {
		t.Fatalf("ParseSession(%q) = %v, %v", id.String(), parsed, err)
	}
	for _, bad := range []string{"", "zz", id.String()[:30], id.String() + "00"} {
		if _, err := ParseSession(bad); err == nil {
			t.Errorf("ParseSession(%q) succeeded", bad)
		}
	}
}

func TestDecodeRejectsMalformedPackets(t *testing.T) {
	good := request(Session{1}, 5)
	if _, ok := decode(good); !ok {
		t.Fatal("a valid request did not decode")
	}
	mutate := func(change func(b []byte) []byte) []byte {
		return change(append([]byte(nil), good...))
	}
	cases := map[string][]byte{
		"empty":       {},
		"too short":   good[:PacketLen-1],
		"too long":    append(append([]byte(nil), good...), 0),
		"bad magic":   mutate(func(b []byte) []byte { b[0] = 'X'; return b }),
		"bad version": mutate(func(b []byte) []byte { b[offVersion] = 9; return b }),
		"bad kind":    mutate(func(b []byte) []byte { b[offKind] = 3; return b }),
	}
	for name, raw := range cases {
		if _, ok := decode(raw); ok {
			t.Errorf("%s: decoded", name)
		}
	}
}

func TestProbesMeasureRoundTrips(t *testing.T) {
	r := startResponder(t)
	id, err := r.Register(testKey)
	if err != nil {
		t.Fatal(err)
	}
	var got collector
	p, err := Start(addrOf(r), id, testKey, 5*time.Millisecond, clockFrom(time.Now()), got.add)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	stats := p.Stop()

	results := got.snapshot()
	if len(results) < 20 {
		t.Fatalf("only %d results in 300 ms at one probe per 5 ms", len(results))
	}
	for i, res := range results {
		if res.Lost {
			t.Fatalf("probe %d reported lost on loopback", res.Seq)
		}
		if res.RTT <= 0 || res.RTT > 200*time.Millisecond {
			t.Fatalf("probe %d: round trip %v on loopback", res.Seq, res.RTT)
		}
		if res.Seq != uint64(i) {
			t.Fatalf("result %d has sequence %d", i, res.Seq)
		}
	}
	if stats.Received != uint64(len(results)) || stats.Lost != 0 || stats.Sent < stats.Received {
		t.Fatalf("stats %+v do not match %d results", stats, len(results))
	}
}

func TestResponderReplyIsRequestSized(t *testing.T) {
	r := startResponder(t)
	id, _ := r.Register(testKey)
	reply := rawExchange(t, r, request(id, 9))
	if len(reply) != PacketLen {
		t.Fatalf("reply is %d bytes, want %d", len(reply), PacketLen)
	}
	got, ok := decode(reply)
	if !ok || got.kind != kindReply || got.session != id || got.seq != 9 || got.clockNs != 42 {
		t.Fatalf("reply %+v does not echo the request", got)
	}
	if !testKey.signed(reply) {
		t.Fatal("the reply is not signed")
	}
}

func TestResponderIgnoresWhatItShould(t *testing.T) {
	r := startResponder(t)
	id, _ := r.Register(testKey)
	another, _ := r.Register(otherKey)
	unknown, _ := NewSession()

	asReply := packetBytes(packet{kind: kindReply, session: id, seq: 1, clockNs: 42}, &testKey)
	oversized := append(request(id, 1), make([]byte, 1000)...)
	unsigned := request(id, 1)
	clear(unsigned[offSig:])
	// A genuine packet seen on the wire, with its sequence number changed
	// by someone who does not hold the key.
	altered := request(id, 1)
	altered[offSeq+7] = 5

	cases := map[string][]byte{
		"unknown session":               request(unknown, 1),
		"signed with another's key":     requestSigned(id, 1, &otherKey),
		"another session, the same key": request(another, 1),
		"not signed":                    unsigned,
		"altered after signing":         altered,
		"a reply, not a request":        asReply,
		"oversized":                     oversized,
		"truncated":                     request(id, 1)[:40],
		"not a probe at all":            []byte("GET / HTTP/1.1\r\n\r\n"),
		"right size, wrong magic":       make([]byte, PacketLen),
	}
	for name, payload := range cases {
		if reply := rawExchange(t, r, payload); reply != nil {
			t.Errorf("%s: got a %d-byte reply, want silence", name, len(reply))
		}
	}

	// Still answering the real thing, once: the same packet sent again by
	// someone who recorded it gets nothing.
	genuine := request(id, 2)
	if rawExchange(t, r, genuine) == nil {
		t.Fatal("a valid request went unanswered")
	}
	if rawExchange(t, r, genuine) != nil {
		t.Fatal("a recorded request was answered a second time")
	}
	// And no longer once unregistered.
	r.Unregister(id)
	if rawExchange(t, r, request(id, 3)) != nil {
		t.Fatal("an unregistered session was answered")
	}
}

func packetBytes(p packet, key *Key) []byte {
	buf := make([]byte, PacketLen)
	p.encode(buf, key)
	return buf
}

// Where a probe comes from does not matter, only its signature: a sender
// behind address translation need not reach the responder from the address
// its data connection has.
func TestResponderAnswersASignedProbeFromAnyAddress(t *testing.T) {
	r := startResponder(t)
	id, _ := r.Register(testKey)
	for seq := uint64(0); seq < 2; seq++ {
		// rawExchange dials from a new port each time; the session was
		// registered with no address at all.
		if rawExchange(t, r, request(id, seq)) == nil {
			t.Fatalf("probe %d went unanswered", seq)
		}
	}
}

func TestEachSequenceNumberIsAnsweredOnce(t *testing.T) {
	var s session
	for _, step := range []struct {
		seq  uint64
		want bool
	}{
		{0, true}, {0, false},
		{1, true}, {3, true}, {2, true}, // out of order is fine
		{2, false}, {3, false}, {1, false},
		{200, true},  // a long gap
		{199, true},  // just behind it
		{137, true},  // the oldest still remembered: 63 behind
		{136, false}, // too old to tell: refused
		{137, false},
		{1 << 62, true}, {200, false},
	} {
		if got := s.fresh(step.seq); got != step.want {
			t.Fatalf("fresh(%d) = %v, want %v", step.seq, got, step.want)
		}
	}
}

func TestResponderRateLimit(t *testing.T) {
	r := startResponder(t)
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	r.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	id, _ := r.Register(testKey)
	answered := func(seq uint64) bool {
		buf := request(id, seq)
		p, _ := decode(buf)
		return r.answer(p, buf)
	}

	// Packets without the key's signature do not use up the allowance.
	for i := 0; i < maxRepliesPerSecond*2; i++ {
		buf := requestSigned(id, uint64(i), &otherKey)
		p, _ := decode(buf)
		if r.answer(p, buf) {
			t.Fatal("a packet signed with another key was answered")
		}
	}

	allowed := 0
	for i := 0; i < maxRepliesPerSecond*3; i++ {
		if answered(uint64(i)) {
			allowed++
		}
	}
	if allowed != maxRepliesPerSecond {
		t.Fatalf("%d replies allowed within one second, want %d", allowed, maxRepliesPerSecond)
	}

	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	if !answered(maxRepliesPerSecond * 3) {
		t.Fatal("still limited a second later")
	}
}

func TestUnansweredProbesAreReportedLost(t *testing.T) {
	r := startResponder(t)
	unknown, _ := NewSession() // the responder will ignore this session

	// A fake clock that jumps 300 ms per reading makes the one-second loss
	// timeout pass quickly.
	var mu sync.Mutex
	var ticks time.Duration
	clock := func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		ticks += 300 * time.Millisecond
		return ticks
	}
	var got collector
	p, err := Start(addrOf(r), unknown, testKey, 300*time.Millisecond, clock, got.add)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(got.snapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	stats := p.Stop()

	results := got.snapshot()
	if len(results) == 0 {
		t.Fatal("no loss reported")
	}
	for _, res := range results {
		if !res.Lost || res.RTT != 0 {
			t.Fatalf("result %+v, want a loss", res)
		}
	}
	if stats.Received != 0 || stats.Lost != uint64(len(results)) {
		t.Fatalf("stats %+v, want %d lost and none received", stats, len(results))
	}
}

func TestStartRejectsBadArguments(t *testing.T) {
	id, _ := NewSession()
	if _, err := Start("127.0.0.1:9", id, testKey, 0, nil, func(Result) {}); err == nil {
		t.Error("Start accepted a nil clock")
	}
	if _, err := Start("127.0.0.1:9", id, testKey, 0, clockFrom(time.Now()), nil); err == nil {
		t.Error("Start accepted a nil handler")
	}
	if _, err := Start("not an address", id, testKey, 0, clockFrom(time.Now()), func(Result) {}); err == nil {
		t.Error("Start accepted a malformed address")
	}
}

// Someone on the path can see a session ID and answer in the responder's
// place. Without the key their replies count for nothing.
func TestProberIgnoresRepliesThatAreNotSigned(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() {
		buf := make([]byte, PacketLen)
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			if n == PacketLen {
				buf[offKind] = kindReply // echoed, but not signed again
				conn.WriteToUDPAddrPort(buf, from)
				otherKey.sign(buf) // and signed with the wrong key
				conn.WriteToUDPAddrPort(buf, from)
			}
		}
	}()
	id, _ := NewSession()
	var got collector
	p, err := Start(conn.LocalAddr().String(), id, testKey, 5*time.Millisecond, clockFrom(time.Now()), got.add)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if stats := p.Stop(); stats.Received != 0 || stats.Sent < 10 {
		t.Fatalf("stats %+v: forged replies were counted", stats)
	}
	if n := len(got.snapshot()); n != 0 {
		t.Fatalf("%d results reported from forged replies", n)
	}
}
