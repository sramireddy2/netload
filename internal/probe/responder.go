package probe

import (
	"errors"
	"net"
	"sync"
	"time"
)

const (
	// A session may be answered this many times per second. The prober's
	// default is 50 per second; this leaves room for faster settings and
	// bounds what even the session's own key holder can draw out.
	maxRepliesPerSecond = 250
	// A probe that arrives out of order is still answered if it is at most
	// this many behind the newest one seen.
	replayWindow = 64
	// Upper bound on sessions held at once, so memory stays bounded whatever
	// the number of connections.
	maxSessions = 4096
)

// Responder echoes probe packets for the sessions it has issued.
type Responder struct {
	conn *net.UDPConn
	now  func() time.Time // replaceable in tests

	mu       sync.Mutex
	sessions map[Session]*session
}

type session struct {
	key Key
	// Replies sent in the one-second window starting at windowStart.
	windowStart time.Time
	replies     int
	// Which sequence numbers have been answered: next is one more than the
	// highest, and bit i of seen stands for next-1-i. A copy of a packet
	// already answered, sent again by someone who recorded it, gets nothing.
	next uint64
	seen uint64
}

// fresh reports whether seq has not been answered before, and marks it.
func (s *session) fresh(seq uint64) bool {
	if seq >= s.next {
		if shift := seq - s.next + 1; shift >= replayWindow {
			s.seen = 0
		} else {
			s.seen <<= shift
		}
		s.seen |= 1
		s.next = seq + 1
		return true
	}
	behind := s.next - 1 - seq
	if behind >= replayWindow || s.seen&(1<<behind) != 0 {
		return false
	}
	s.seen |= 1 << behind
	return true
}

// NewResponder answers probes arriving on conn. Call Serve to start.
func NewResponder(conn *net.UDPConn) *Responder {
	return &Responder{conn: conn, now: time.Now, sessions: map[Session]*session{}}
}

// Port is the UDP port the responder listens on.
func (r *Responder) Port() int {
	return r.conn.LocalAddr().(*net.UDPAddr).Port
}

// Register issues a session that will be answered only for packets signed
// with key.
func (r *Responder) Register(key Key) (Session, error) {
	id, err := NewSession()
	if err != nil {
		return id, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.sessions) >= maxSessions {
		return id, errors.New("probe: too many sessions")
	}
	r.sessions[id] = &session{key: key}
	return id, nil
}

// Unregister stops answering a session.
func (r *Responder) Unregister(id Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.sessions, id)
}

// answer decides whether the request in buf, already parsed as p, gets a
// reply, and if so turns buf into that reply: the request with its kind
// changed and signed again, the same size, nothing of the responder's own.
func (r *Responder) answer(p packet, buf []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sessions[p.session]
	// The signature is checked before anything is counted, so that packets
	// from someone without the key cost the session nothing.
	if !ok || !s.key.signed(buf) || !s.fresh(p.seq) || !s.allow(r.now()) {
		return false
	}
	buf[offKind] = kindReply
	s.key.sign(buf)
	return true
}

// allow counts one reply against the session's rate limit.
func (s *session) allow(now time.Time) bool {
	if elapsed := now.Sub(s.windowStart); elapsed < 0 || elapsed >= time.Second {
		s.windowStart = now
		s.replies = 0
	}
	if s.replies >= maxRepliesPerSecond {
		return false
	}
	s.replies++
	return true
}

// Serve answers probes until the connection is closed.
func (r *Responder) Serve() error {
	// One byte larger than a probe, so an oversized datagram is seen as such
	// rather than silently cut down to a valid length.
	buf := make([]byte, PacketLen+1)
	for {
		n, from, err := r.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			return err
		}
		p, ok := decode(buf[:n])
		if !ok || p.kind != kindRequest || !r.answer(p, buf[:PacketLen]) {
			continue
		}
		r.conn.WriteToUDPAddrPort(buf[:PacketLen], from)
	}
}

// Close stops Serve.
func (r *Responder) Close() error { return r.conn.Close() }
