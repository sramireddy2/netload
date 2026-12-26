package transfer

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"netload/internal/probe"
	"netload/internal/secure"
	"netload/internal/wire"
)

const testToken = "test-token"

// startReceiver runs a receiver, with an echo responder, on loopback ports
// for the length of the test.
func startReceiver(t *testing.T, overwrite bool) (addr, root string) {
	t.Helper()
	return startReceiverWith(t, overwrite, true)
}

func startReceiverWith(t *testing.T, overwrite, probes bool) (addr, root string) {
	t.Helper()
	root = t.TempDir()
	receiver, err := NewReceiver(root, testToken, overwrite)
	if err != nil {
		t.Fatal(err)
	}
	// A connection the test left open is only given up by the receiver
	// after the test has ended, and a test must not be logged to by then.
	var logging sync.Mutex
	ended := false
	receiver.Logf = func(format string, args ...any) {
		logging.Lock()
		defer logging.Unlock()
		if !ended {
			t.Logf(format, args...)
		}
	}
	t.Cleanup(func() {
		logging.Lock()
		ended = true
		logging.Unlock()
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if probes {
		udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		receiver.Probes = probe.NewResponder(udp)
		go receiver.Probes.Serve()
		t.Cleanup(func() { receiver.Probes.Close() })
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		receiver.Serve(listener)
	}()
	t.Cleanup(func() {
		listener.Close()
		<-done
	})
	return listener.Addr().String(), root
}

func randomFile(t *testing.T, size int) (path string, content []byte) {
	t.Helper()
	content = make([]byte, size)
	if _, err := rand.Read(content); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	return path, content
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// eventually polls until cond holds: the receiver finishes its side of a
// connection a moment after the client's side returns.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRoundTrip(t *testing.T) {
	addr, root := startReceiver(t, false)
	// Not a multiple of the chunk or packet size, to exercise the tail.
	src, content := randomFile(t, 3*wire.DataChunk+12345)

	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "models/deep/a.bin"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "models", "deep", "a.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("received file differs from the source")
	}
	sum := sha256.Sum256(content)
	if res.SHA256 != hex.EncodeToString(sum[:]) || res.Bytes != int64(len(content)) {
		t.Fatalf("result reports %d bytes, sha %s", res.Bytes, res.SHA256)
	}
	if exists(filepath.Join(root, "models", "deep", "a.bin"+PartialSuffix)) {
		t.Fatal("partial file left behind after a successful transfer")
	}
}

func TestEmptyFile(t *testing.T) {
	addr, root := startReceiver(t, false)
	src, _ := randomFile(t, 0)
	if _, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "empty"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "empty"))
	if err != nil || info.Size() != 0 {
		t.Fatalf("empty file: %v, %v", info, err)
	}
}

// Every pacing mode must deliver the file intact, and the modes that use the
// token bucket must never beat the cap.
func TestPacedRoundTrip(t *testing.T) {
	const size = 1 << 20    // 1 MiB
	const rate = 16_000_000 // 16 Mbit/s: about 0.52 s
	expected := time.Duration(float64(size) * 8 / rate * float64(time.Second))

	for _, mode := range []Pacing{PacingUser, PacingKernel, PacingBoth} {
		t.Run(string(mode), func(t *testing.T) {
			addr, root := startReceiver(t, false)
			src, content := randomFile(t, size)
			res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src,
				RemoteName: "paced.bin", RateBps: rate, Pacing: mode})
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(root, "paced.bin"))
			if err != nil || !bytes.Equal(got, content) {
				t.Fatalf("received file differs from the source (%v)", err)
			}
			took := time.Duration(res.Seconds * float64(time.Second))
			t.Logf("%s: %v for %d bytes at a %d bit/s cap (ideal %v)", mode, took, size, rate, expected)
			if mode != PacingKernel && took < expected*95/100 {
				t.Errorf("finished in %v, faster than the cap allows (%v)", took, expected)
			}
			// Generous, because a loaded test machine wakes sleepers late;
			// the bench measures the rate precisely.
			if took > expected*125/100 {
				t.Errorf("took %v, much slower than the cap allows (%v)", took, expected)
			}
		})
	}
}

func TestWrongTokenIsRejected(t *testing.T) {
	addr, root := startReceiver(t, false)
	src, _ := randomFile(t, 1000)
	_, err := Send(SendOptions{Addr: addr, Token: "wrong", LocalPath: src, RemoteName: "a.bin"})
	if !errors.Is(err, secure.ErrRefused) {
		t.Fatalf("got %v, want the receiver's refusal", err)
	}
	if exists(filepath.Join(root, "a.bin")) || exists(filepath.Join(root, "a.bin"+PartialSuffix)) {
		t.Fatal("a rejected sender created a file")
	}
}

func TestExistingFile(t *testing.T) {
	src, content := randomFile(t, 5000)

	addr, root := startReceiver(t, false)
	if err := os.WriteFile(filepath.Join(root, "a.bin"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "a.bin"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("got %v, want an 'already exists' error", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.bin")); string(got) != "original" {
		t.Fatal("existing file was modified without --overwrite")
	}

	addr, root = startReceiver(t, true)
	if err := os.WriteFile(filepath.Join(root, "a.bin"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "a.bin"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "a.bin")); !bytes.Equal(got, content) {
		t.Fatal("file was not replaced with --overwrite")
	}
}

func TestValidateName(t *testing.T) {
	good := []string{"a", "a.bin", "models/a.bin", "a/b/c/d", "..a", "a..b", "a b", "ünï/cødé"}
	for _, name := range good {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v, want ok", name, err)
		}
	}
	bad := []string{
		"", ".", "..", "/etc/passwd", "/a", "../a", "a/../b", "a/..", "a/./b", "./a",
		"a//b", "a/", `a\b`, `..\a`, "a\x00b", "a" + PartialSuffix, "\xff\xfe",
		strings.Repeat("a", 5000),
	}
	for _, name := range bad {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) = ok, want an error", name)
		}
	}
}

// rawClient speaks the wire protocol by hand, to send things Send never would.
type rawClient struct {
	t      *testing.T
	conn   net.Conn // encrypted, and past the proof of the secret
	key    probe.Key
	frames *wire.Reader
}

func dialRaw(t *testing.T, addr string) *rawClient {
	t.Helper()
	c, err := dialRawAs(t, addr, testToken)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// dialRawAs connects, encrypts and proves the given secret, as a sender
// does before its first frame.
func dialRawAs(t *testing.T, addr, secret string) (*rawClient, error) {
	t.Helper()
	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	conn, err := secure.Client(raw, []byte(secret), 10*time.Second)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	return &rawClient{t: t, conn: conn, key: probe.Key(conn.ProbeKey), frames: wire.NewReader(conn)}, nil
}

// hello opens a transfer that starts from nothing: HELLO, then START at
// zero. It returns the error the receiver answered HELLO with, if any.
func (c *rawClient) hello(name string, size int64) error {
	c.t.Helper()
	_, err := c.offer(wire.Hello{Version: wire.Version, Name: name, Size: size})
	if err != nil {
		return err
	}
	c.start(0)
	return nil
}

// offer sends HELLO and returns the receiver's ACCEPT, or the error it
// answered with.
func (c *rawClient) offer(h wire.Hello) (wire.Accept, error) {
	c.t.Helper()
	if err := wire.WriteControl(c.conn, wire.TypeHello, h); err != nil {
		c.t.Fatal(err)
	}
	frame, err := c.frames.Next()
	if err != nil {
		c.t.Fatal(err)
	}
	var accept wire.Accept
	return accept, frame.Control(wire.TypeAccept, &accept)
}

func (c *rawClient) start(offset int64) {
	c.t.Helper()
	if err := wire.WriteControl(c.conn, wire.TypeStart, wire.Start{Offset: offset}); err != nil {
		c.t.Fatal(err)
	}
}

func TestReceiverRefusesEscapingNames(t *testing.T) {
	addr, root := startReceiver(t, true)
	outside := t.TempDir()

	// A symlink inside the root that points outside it, as a directory and
	// as the file itself.
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "victim"), []byte("untouched"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim"), filepath.Join(root, "filelink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		"../evil", "/etc/evil", "a/../../evil", "link/evil", "filelink", "dir", "x" + PartialSuffix,
	} {
		err := dialRaw(t, addr).hello(name, 4)
		var remote *wire.RemoteError
		if !errors.As(err, &remote) {
			t.Errorf("name %q: got %v, want the receiver to refuse it", name, err)
		}
	}

	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("something was written outside the root: %v", entries)
	}
	if got, _ := os.ReadFile(filepath.Join(outside, "victim")); string(got) != "untouched" {
		t.Error("a file outside the root was modified")
	}
	if exists(filepath.Join(filepath.Dir(root), "evil")) {
		t.Error("a file was created above the root")
	}
}

func TestInterruptedTransferLeavesOnlyAPartialFile(t *testing.T) {
	addr, root := startReceiver(t, false)
	c := dialRaw(t, addr)
	if err := c.hello("big.bin", 100_000); err != nil {
		t.Fatal(err)
	}
	if _, err := c.conn.Write(wire.AppendData(nil, 0, make([]byte, 40_000))); err != nil {
		t.Fatal(err)
	}
	c.conn.Close() // the connection drops mid-transfer

	partial := filepath.Join(root, "big.bin"+PartialSuffix)
	eventually(t, "the partial file to hold the bytes sent so far", func() bool {
		info, err := os.Stat(partial)
		return err == nil && info.Size() == 40_000
	})
	if exists(filepath.Join(root, "big.bin")) {
		t.Fatal("an interrupted transfer produced a finished-looking file")
	}
}

func TestCorruptedFileIsRejectedAndRemoved(t *testing.T) {
	addr, root := startReceiver(t, false)
	c := dialRaw(t, addr)
	data := []byte("these bytes do not match the checksum below")
	if err := c.hello("bad.bin", int64(len(data))); err != nil {
		t.Fatal(err)
	}
	c.conn.Write(wire.AppendData(nil, 0, data))
	wrong := sha256.Sum256([]byte("something else"))
	wire.WriteControl(c.conn, wire.TypeDone, wire.Done{Size: int64(len(data)), SHA256: hex.EncodeToString(wrong[:])})

	frame, err := c.frames.Next()
	if err != nil {
		t.Fatal(err)
	}
	var result wire.Result
	if err := frame.Control(wire.TypeResult, &result); err != nil {
		t.Fatal(err)
	}
	if result.OK || !strings.Contains(result.Message, "checksum") {
		t.Fatalf("got %+v, want a checksum failure", result)
	}
	eventually(t, "the corrupt partial file to be removed", func() bool {
		return !exists(filepath.Join(root, "bad.bin"+PartialSuffix))
	})
	if exists(filepath.Join(root, "bad.bin")) {
		t.Fatal("a corrupt file was moved into place")
	}
}

func TestReceiverRejectsProtocolViolations(t *testing.T) {
	addr, _ := startReceiver(t, false)

	expectError := func(name string, c *rawClient, want string) {
		t.Helper()
		frame, err := c.frames.Next()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}
		var discard wire.Result
		err = frame.Control(wire.TypeResult, &discard)
		var remote *wire.RemoteError
		if !errors.As(err, &remote) || !strings.Contains(remote.Message, want) {
			t.Errorf("%s: got %v, want a remote error containing %q", name, err, want)
		}
	}

	c := dialRaw(t, addr)
	if err := c.hello("order.bin", 100); err != nil {
		t.Fatal(err)
	}
	c.conn.Write(wire.AppendData(nil, 50, make([]byte, 10)))
	expectError("out-of-order data", c, "out of order")

	c = dialRaw(t, addr)
	if err := c.hello("toomuch.bin", 10); err != nil {
		t.Fatal(err)
	}
	c.conn.Write(wire.AppendData(nil, 0, make([]byte, 11)))
	expectError("more data than announced", c, "more data")

	c = dialRaw(t, addr)
	if err := c.hello("twice.bin", 10); err != nil {
		t.Fatal(err)
	}
	wire.WriteControl(c.conn, wire.TypeHello, wire.Hello{})
	expectError("second HELLO", c, "unexpected HELLO")

	// A short file: DONE arrives before all announced bytes.
	c = dialRaw(t, addr)
	if err := c.hello("short.bin", 10); err != nil {
		t.Fatal(err)
	}
	c.conn.Write(wire.AppendData(nil, 0, make([]byte, 4)))
	sum := sha256.Sum256(make([]byte, 4))
	wire.WriteControl(c.conn, wire.TypeDone, wire.Done{Size: 4, SHA256: hex.EncodeToString(sum[:])})
	frame, err := c.frames.Next()
	if err != nil {
		t.Fatal(err)
	}
	var result wire.Result
	if err := frame.Control(wire.TypeResult, &result); err != nil || result.OK || !strings.Contains(result.Message, "size mismatch") {
		t.Errorf("short file: got %+v (%v), want a size mismatch", result, err)
	}

	// Data may not come before START.
	c = dialRaw(t, addr)
	if _, err := c.offer(wire.Hello{Version: wire.Version, Name: "early.bin", Size: 10}); err != nil {
		t.Fatal(err)
	}
	c.conn.Write(wire.AppendData(nil, 0, make([]byte, 10)))
	expectError("data before START", c, "expected a START")

	// START may only name what the receiver offered, or zero.
	c = dialRaw(t, addr)
	if _, err := c.offer(wire.Hello{Version: wire.Version, Name: "skip.bin", Size: 10}); err != nil {
		t.Fatal(err)
	}
	c.start(5)
	expectError("START at an offset never offered", c, "only 0 or 0 is possible")

	// The same destination cannot be written by two transfers at once, and
	// the second is told that this is a passing condition.
	first := dialRaw(t, addr)
	if err := first.hello("busy.bin", 10); err != nil {
		t.Fatal(err)
	}
	err = dialRaw(t, addr).hello("busy.bin", 10)
	var remote *wire.RemoteError
	if !errors.As(err, &remote) || !strings.Contains(remote.Message, "in progress") || remote.Code != wire.CodeBusy {
		t.Errorf("concurrent transfer: got %v, want 'in progress' marked busy", err)
	}

	// Nor by two runs of the sending command, each with its own identity.
	a := dialRaw(t, addr)
	if _, err := a.offer(wire.Hello{Version: wire.Version, Name: "mine.bin", Size: 10, Transfer: "run-a"}); err != nil {
		t.Fatal(err)
	}
	_, err = dialRaw(t, addr).offer(wire.Hello{Version: wire.Version, Name: "mine.bin", Size: 10, Transfer: "run-b"})
	if !errors.As(err, &remote) || remote.Code != wire.CodeBusy {
		t.Errorf("another run's transfer: got %v, want busy", err)
	}
}

func TestParseRate(t *testing.T) {
	good := map[string]uint64{
		"16mbit": 16_000_000, "16Mbit": 16_000_000, " 500kbit ": 500_000, "2.5gbit": 2_500_000_000,
		"8000": 8000, "8000bit": 8000, "1.5 mbit": 1_500_000,
	}
	for in, want := range good {
		if got, err := ParseRate(in); err != nil || got != want {
			t.Errorf("ParseRate(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "fast", "0", "0mbit", "-5mbit", "16mb", "nan", "inf", "mbit", "1e30gbit"} {
		if got, err := ParseRate(in); err == nil {
			t.Errorf("ParseRate(%q) = %d, want an error", in, got)
		}
	}
}

func TestParseTargetAndRemoteName(t *testing.T) {
	targets := []struct{ in, host, path string }{
		{"server:models/", "server", "models/"},
		{"server:", "server", ""},
		{"10.0.0.5:/data/a.bin", "10.0.0.5", "/data/a.bin"},
		{"[::1]:x/y", "::1", "x/y"},
	}
	for _, c := range targets {
		host, path, err := ParseTarget(c.in)
		if err != nil || host != c.host || path != c.path {
			t.Errorf("ParseTarget(%q) = %q, %q, %v", c.in, host, path, err)
		}
	}
	for _, in := range []string{"server", ":path", "[::1]", ""} {
		if _, _, err := ParseTarget(in); err == nil {
			t.Errorf("ParseTarget(%q): want an error", in)
		}
	}

	names := []struct{ local, remote, want string }{
		{"/home/me/model.pt", "", "model.pt"},
		{"/home/me/model.pt", "models/", "models/model.pt"},
		{"/home/me/model.pt", "/models/", "models/model.pt"},
		{"model.pt", "renamed.pt", "renamed.pt"},
		{"model.pt", "//a/b.pt", "a/b.pt"},
	}
	for _, c := range names {
		got, err := RemoteName(c.local, c.remote)
		if err != nil || got != c.want {
			t.Errorf("RemoteName(%q, %q) = %q, %v; want %q", c.local, c.remote, got, err, c.want)
		}
	}
	for _, remote := range []string{"../x", "a/../../x", "a/./b"} {
		if _, err := RemoteName("f", remote); err == nil {
			t.Errorf("RemoteName(f, %q): want an error", remote)
		}
	}
}
