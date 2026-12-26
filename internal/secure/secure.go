// Package secure turns a TCP connection into an encrypted one between two
// ends that share a secret.
//
// Encryption is TLS 1.3 from the standard library. The certificate is a
// throwaway: it gives the connection its keys and says nothing about who is
// there. That is settled by the secret, which never crosses the wire:
// each end sends a keyed hash of a value that TLS derives from this one
// session's keys (the exporter of RFC 5705, used as in RFC 9266).
//
//	client -> server   version, HMAC-SHA256(secret, "client" | exporter)
//	server -> client   verdict, HMAC-SHA256(secret, "server" | exporter)
//
// Someone in the middle holds two TLS sessions with two different exporter
// values, and cannot turn a proof made for one into a proof for the other.
// The client proves itself first, so a stranger who connects learns nothing
// that helps guess the secret; only someone already able to intercept the
// client's connections gets a proof to test guesses against. A secret that is
// long and random makes even that useless.
package secure

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"time"
)

const (
	proofVersion = 1
	proofLen     = sha256.Size

	verdictOK      = 1
	verdictRefused = 0

	labelAuth  = "EXPORTER-netload-auth-v1"
	labelProbe = "EXPORTER-netload-probe-v1"

	// KeyLen is the size of the key each end derives for signing echo probes.
	KeyLen = 32

	// MaxPlaintext is the most data one TLS record carries, and
	// RecordOverhead is what TLS 1.3 adds to each record on the wire: a
	// 5-byte header, one byte for the content type and a 16-byte tag.
	MaxPlaintext   = 16384
	RecordOverhead = 22
)

var (
	// ErrRefused: the server said the client does not hold its secret.
	ErrRefused = errors.New("the receiver refused: this side does not hold its secret (wrong token?)")
	// ErrImpostor: whoever answered could not prove it holds the secret.
	ErrImpostor = errors.New("the other end could not prove it holds the secret: not the receiver that was asked for")
	// ErrBadProof: a client could not prove it holds the secret.
	ErrBadProof = errors.New("the sender could not prove it holds the secret")
)

// Conn is an encrypted connection whose two ends have proved to each other
// that they hold the same secret.
type Conn struct {
	*tls.Conn
	// ProbeKey is known to the two ends of this connection and nobody else.
	ProbeKey [KeyLen]byte
}

// Identity is a server's throwaway key and certificate. Make one per process.
type Identity struct {
	cert tls.Certificate
}

// NewIdentity generates a fresh key and a self-signed certificate for it.
func NewIdentity() (*Identity, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &Identity{cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}}, nil
}

func proof(secret []byte, role string, exporter []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(role))
	mac.Write([]byte{0})
	mac.Write(exporter)
	return mac.Sum(nil)
}

// finish derives what both ends need from a completed handshake.
func finish(c *tls.Conn) (auth []byte, out *Conn, err error) {
	state := c.ConnectionState()
	if state.Version != tls.VersionTLS13 {
		return nil, nil, errors.New("not TLS 1.3")
	}
	if auth, err = state.ExportKeyingMaterial(labelAuth, nil, 32); err != nil {
		return nil, nil, err
	}
	key, err := state.ExportKeyingMaterial(labelProbe, nil, KeyLen)
	if err != nil {
		return nil, nil, err
	}
	out = &Conn{Conn: c}
	copy(out.ProbeKey[:], key)
	return auth, out, nil
}

// Client encrypts conn and proves, both ways, that the two ends hold secret.
// The whole exchange must finish within timeout. On failure conn is left
// open for the caller to close.
func Client(conn net.Conn, secret []byte, timeout time.Duration) (*Conn, error) {
	if len(secret) == 0 {
		return nil, errors.New("secure: a secret is required")
	}
	c := tls.Client(conn, &tls.Config{
		MinVersion: tls.VersionTLS13,
		// The certificate is a throwaway and is not what identifies the
		// server: the proof below is, and it is bound to this session.
		InsecureSkipVerify: true, //nolint:gosec
		// Records of full size from the first byte: the bytes are paced
		// underneath, so small records would only add overhead.
		DynamicRecordSizingDisabled: true,
	})
	c.SetDeadline(time.Now().Add(timeout))
	defer c.SetDeadline(time.Time{})
	if err := c.Handshake(); err != nil {
		return nil, fmt.Errorf("starting encryption: %w", err)
	}
	auth, out, err := finish(c)
	if err != nil {
		return nil, fmt.Errorf("starting encryption: %w", err)
	}
	hello := append([]byte{proofVersion}, proof(secret, "client", auth)...)
	if _, err := c.Write(hello); err != nil {
		return nil, fmt.Errorf("proving the secret: %w", err)
	}
	var answer [1 + proofLen]byte
	if _, err := io.ReadFull(c, answer[:]); err != nil {
		return nil, fmt.Errorf("waiting for the receiver's proof: %w", err)
	}
	// The verdict byte is only believed together with a valid proof, or a
	// stranger could say "refused" to anyone.
	if !hmac.Equal(answer[1:], proof(secret, "server", auth)) {
		if answer[0] == verdictRefused {
			return nil, ErrRefused
		}
		return nil, ErrImpostor
	}
	return out, nil
}

// Server is Client's counterpart.
func Server(conn net.Conn, id *Identity, secret []byte, timeout time.Duration) (*Conn, error) {
	if len(secret) == 0 {
		return nil, errors.New("secure: a secret is required")
	}
	c := tls.Server(conn, &tls.Config{
		MinVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{id.cert},
		SessionTicketsDisabled: true, // every connection proves the secret afresh
	})
	c.SetDeadline(time.Now().Add(timeout))
	defer c.SetDeadline(time.Time{})
	if err := c.Handshake(); err != nil {
		return nil, fmt.Errorf("starting encryption: %w", err)
	}
	auth, out, err := finish(c)
	if err != nil {
		return nil, fmt.Errorf("starting encryption: %w", err)
	}
	var hello [1 + proofLen]byte
	if _, err := io.ReadFull(c, hello[:]); err != nil {
		return nil, fmt.Errorf("waiting for the sender's proof: %w", err)
	}
	if hello[0] != proofVersion || !hmac.Equal(hello[1:], proof(secret, "client", auth)) {
		// Say so, with nothing a guesser could use: the refusal carries no
		// proof of ours.
		var refusal [1 + proofLen]byte
		refusal[0] = verdictRefused
		c.Write(refusal[:])
		return nil, ErrBadProof
	}
	answer := append([]byte{verdictOK}, proof(secret, "server", auth)...)
	if _, err := c.Write(answer); err != nil {
		return nil, fmt.Errorf("proving the secret: %w", err)
	}
	return out, nil
}
