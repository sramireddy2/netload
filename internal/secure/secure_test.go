package secure

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

const wait = 5 * time.Second

func identity(t *testing.T) *Identity {
	t.Helper()
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// pair connects a client holding clientSecret to a server holding
// serverSecret over a real TCP connection and returns both outcomes.
func pair(t *testing.T, clientSecret, serverSecret []byte) (client, server *Conn, clientErr, serverErr error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	id := identity(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		raw, err := l.Accept()
		if err != nil {
			serverErr = err
			return
		}
		t.Cleanup(func() { raw.Close() })
		server, serverErr = Server(raw, id, serverSecret, wait)
	}()
	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	client, clientErr = Client(raw, clientSecret, wait)
	<-done
	return
}

func TestBothEndsHoldingTheSecretGetAnEncryptedConnection(t *testing.T) {
	secret := []byte("a long shared secret")
	client, server, cerr, serr := pair(t, secret, secret)
	if cerr != nil || serr != nil {
		t.Fatalf("client: %v, server: %v", cerr, serr)
	}
	if client.ProbeKey != server.ProbeKey || client.ProbeKey == ([KeyLen]byte{}) {
		t.Fatal("the two ends did not derive the same probe key")
	}
	if v := client.ConnectionState().Version; v != tls.VersionTLS13 {
		t.Fatalf("TLS version %x, want 1.3", v)
	}
	go client.Write([]byte("across"))
	got := make([]byte, 6)
	if _, err := io.ReadFull(server, got); err != nil || !bytes.Equal(got, []byte("across")) {
		t.Fatalf("read %q, %v", got, err)
	}

	// A second connection has its own keys.
	again, _, cerr, serr := pair(t, secret, secret)
	if cerr != nil || serr != nil {
		t.Fatalf("second connection: client %v, server %v", cerr, serr)
	}
	if again.ProbeKey == client.ProbeKey {
		t.Fatal("two connections derived the same probe key")
	}
}

func TestAWrongSecretIsRefusedOnBothEnds(t *testing.T) {
	_, _, cerr, serr := pair(t, []byte("the wrong secret"), []byte("the right secret"))
	if !errors.Is(cerr, ErrRefused) {
		t.Errorf("client: %v, want ErrRefused", cerr)
	}
	if !errors.Is(serr, ErrBadProof) {
		t.Errorf("server: %v, want ErrBadProof", serr)
	}
}

// relay stands between a client and the real server: it completes TLS with
// each (which a throwaway certificate cannot prevent) and passes the proofs
// along. Each proof is bound to the session it was made for, so neither end
// accepts.
func TestSomeoneInTheMiddleCannotPassTheProofsAlong(t *testing.T) {
	secret := []byte("a long shared secret")
	realServer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer realServer.Close()
	middle, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer middle.Close()

	serverErr := make(chan error, 1)
	go func() {
		raw, err := realServer.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer raw.Close()
		_, err = Server(raw, identity(t), secret, wait)
		serverErr <- err
	}()
	go func() {
		fromClient, err := middle.Accept()
		if err != nil {
			return
		}
		defer fromClient.Close()
		id := identity(t)
		inner := tls.Server(fromClient, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{id.cert}})
		toServer, err := tls.Dial("tcp", realServer.Addr().String(), &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer toServer.Close()
		go io.Copy(toServer, inner)
		io.Copy(inner, toServer)
	}()

	raw, err := net.Dial("tcp", middle.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_, clientErr := Client(raw, secret, wait)
	if clientErr == nil {
		t.Fatal("the client accepted a connection that someone else terminates")
	}
	if err := <-serverErr; !errors.Is(err, ErrBadProof) {
		t.Fatalf("server: %v, want ErrBadProof", err)
	}
}

// A stranger who answers "refused" without holding the secret is not
// believed to be the receiver.
func TestAStrangerCannotSpeakForTheReceiver(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, verdict := range []byte{verdictOK, verdictRefused} {
		go func() {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			defer raw.Close()
			id := identity(t)
			c := tls.Server(raw, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{id.cert}})
			var hello [1 + proofLen]byte
			io.ReadFull(c, hello[:])
			var answer [1 + proofLen]byte
			answer[0] = verdict
			c.Write(answer[:])
			time.Sleep(100 * time.Millisecond)
		}()
		raw, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, err = Client(raw, []byte("a long shared secret"), wait)
		raw.Close()
		// "Refused" from a stranger reads as a refusal, which is harmless:
		// the client gives up either way. "OK" must not be believed.
		if err == nil {
			t.Fatalf("verdict %d from a stranger was accepted", verdict)
		}
		if verdict == verdictOK && !errors.Is(err, ErrImpostor) {
			t.Fatalf("verdict OK from a stranger: %v, want ErrImpostor", err)
		}
	}
}

func TestOnlyTLS13AndASecret(t *testing.T) {
	if _, err := Client(nil, nil, wait); err == nil {
		t.Error("Client accepted an empty secret")
	}
	if _, err := Server(nil, identity(t), nil, wait); err == nil {
		t.Error("Server accepted an empty secret")
	}
	// A peer that only speaks TLS 1.2 gets nowhere.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		raw, err := l.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		Server(raw, identity(t), []byte("secret"), wait)
	}()
	_, err = tls.Dial("tcp", l.Addr().String(), &tls.Config{MaxVersion: tls.VersionTLS12, InsecureSkipVerify: true})
	if err == nil {
		t.Error("a TLS 1.2 client completed a handshake")
	}
}
