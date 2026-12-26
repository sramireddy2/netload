// Package probe measures round-trip time with small UDP echo packets.
//
// The data connection's own round-trip time says how the upload's packets are
// doing. Probes say what a different, small flow experiences on the same
// path, which is the thing netload exists to protect: a call or a game sends
// packets like these.
//
// The sender (Prober) transmits one fixed-size packet at a steady interval.
// The receiver (Responder) sends each one straight back. Every packet is 64
// bytes:
//
//	bytes  0-3   magic "NLPR"
//	byte   4     version (2)
//	byte   5     kind: 1 request, 2 reply
//	bytes  6-7   zero
//	bytes  8-23  session ID
//	bytes 24-31  sequence number, big-endian
//	bytes 32-39  sender's clock in nanoseconds, big-endian (informational)
//	bytes 40-63  signature: the first 24 bytes of HMAC-SHA256 over bytes 0-39
//
// The signing key belongs to one transfer connection. Both ends derive it
// from that connection's encryption keys, so it never travels anywhere and
// nobody else has it.
//
// An open UDP echo service is a liability: it can be used to bounce traffic at
// someone else. The responder therefore answers only packets that
//
//   - are exactly 64 bytes and well-formed,
//   - carry a session ID it issued over an authenticated transfer connection,
//   - are signed with that connection's key,
//   - have a sequence number it has not answered before, and
//   - stay under a per-session rate limit,
//
// and its reply is never larger than the request. Everything else is dropped
// without an answer. Where a packet comes from is not checked: a sender
// behind address translation may reach the responder from a different
// address than its data connection does, and an address proves nothing that
// the signature does not.
package probe

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

const (
	// PacketLen is the size of every probe packet, request or reply.
	PacketLen = 64
	// SessionLen is the size of a session ID.
	SessionLen = 16

	// KeyLen is the size of a signing key.
	KeyLen = 32

	version     = 2
	kindRequest = 1
	kindReply   = 2

	offVersion = 4
	offKind    = 5
	offSession = 8
	offSeq     = 24
	offClock   = 32
	offSig     = 40
	sigLen     = PacketLen - offSig
)

// Key signs one transfer connection's probes.
type Key [KeyLen]byte

// sign writes the signature of buf's first 40 bytes into its last 24.
func (k *Key) sign(buf []byte) {
	mac := hmac.New(sha256.New, k[:])
	mac.Write(buf[:offSig])
	var sum [sha256.Size]byte
	copy(buf[offSig:PacketLen], mac.Sum(sum[:0]))
}

// signed reports whether buf carries this key's signature.
func (k *Key) signed(buf []byte) bool {
	mac := hmac.New(sha256.New, k[:])
	mac.Write(buf[:offSig])
	var sum [sha256.Size]byte
	return hmac.Equal(buf[offSig:PacketLen], mac.Sum(sum[:0])[:sigLen])
}

var magic = [4]byte{'N', 'L', 'P', 'R'}

// Session identifies one transfer's probes. It is random, issued by the
// responder, and handed to the sender over the transfer connection.
type Session [SessionLen]byte

// NewSession returns a random session ID.
func NewSession() (Session, error) {
	var s Session
	_, err := rand.Read(s[:])
	return s, err
}

func (s Session) String() string { return hex.EncodeToString(s[:]) }

// ParseSession reads a session ID as written by String.
func ParseSession(text string) (Session, error) {
	var s Session
	raw, err := hex.DecodeString(text)
	if err != nil || len(raw) != SessionLen {
		return s, errors.New("probe: malformed session ID")
	}
	copy(s[:], raw)
	return s, nil
}

// packet is a parsed probe.
type packet struct {
	kind    byte
	session Session
	seq     uint64
	clockNs uint64
}

// encode writes p into buf, which must be PacketLen bytes, and signs it.
func (p packet) encode(buf []byte, key *Key) {
	clear(buf[:PacketLen])
	copy(buf, magic[:])
	buf[offVersion] = version
	buf[offKind] = p.kind
	copy(buf[offSession:], p.session[:])
	binary.BigEndian.PutUint64(buf[offSeq:], p.seq)
	binary.BigEndian.PutUint64(buf[offClock:], p.clockNs)
	key.sign(buf)
}

// decode parses a datagram, reporting false for anything that is not a
// well-formed probe of exactly the right size. It does not check the
// signature: that takes the key, which is found by the session.
func decode(buf []byte) (packet, bool) {
	var p packet
	if len(buf) != PacketLen || [4]byte(buf[:4]) != magic || buf[offVersion] != version {
		return p, false
	}
	p.kind = buf[offKind]
	if p.kind != kindRequest && p.kind != kindReply {
		return p, false
	}
	copy(p.session[:], buf[offSession:])
	p.seq = binary.BigEndian.Uint64(buf[offSeq:])
	p.clockNs = binary.BigEndian.Uint64(buf[offClock:])
	return p, true
}
