package transfer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"netload/internal/secure"
	"netload/internal/wire"
)

// startFileReceiver runs a receiver for the one file at path.
func startFileReceiver(t *testing.T, path string, overwrite bool) (string, *Receiver) {
	t.Helper()
	receiver, err := NewFileReceiver(path, testToken, overwrite)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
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
	return listener.Addr().String(), receiver
}

// A receiver started for one file puts the bytes where it was started for.
// What the sender calls the file changes nothing.
func TestFileReceiverStoresWhereItWasStartedFor(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "the one file.bin")
	addr, receiver := startFileReceiver(t, final, false)
	src, content := randomFile(t, 300_000)

	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "somewhere/else/entirely.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(final); !bytes.Equal(got, content) {
		t.Fatal("the file did not arrive where the receiver was started for")
	}
	if exists(filepath.Join(dir, "somewhere")) || exists(final+PartialSuffix) {
		t.Fatal("the sender's name was used for something")
	}
	if res.Bytes != int64(len(content)) {
		t.Fatalf("result %+v", res)
	}
	// The sender read the verdict and said so: the receiver knows its work
	// is done.
	eventually(t, "the receiver to know the sender heard", func() bool {
		a := receiver.Activity()
		return a.Delivered && a.Acknowledged && a.Open == 0
	})

	// A second sender finds the file there.
	_, err = Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "x.bin"})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second upload got %v, want 'already exists'", err)
	}
}

func TestFileReceiverWantsACleanAbsolutePath(t *testing.T) {
	for _, path := range []string{"relative.bin", "", "/tmp/../etc/x", "/tmp/x" + PartialSuffix} {
		if _, err := NewFileReceiver(path, testToken, false); err == nil {
			t.Errorf("NewFileReceiver(%q) succeeded", path)
		}
	}
}

// A verdict that may not have arrived is not counted as heard: the receiver
// goes on waiting for the sender to come back for it.
func TestVerdictIsOnlyHeardWithAGoodbye(t *testing.T) {
	final := filepath.Join(t.TempDir(), "f.bin")
	addr, receiver := startFileReceiver(t, final, false)
	content := []byte("ten bytes!")
	sum := sha256.Sum256(content)

	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := secure.Client(raw, []byte(testToken), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c := &rawClient{t: t, conn: conn, frames: wire.NewReader(conn)}
	if err := c.hello("f.bin", int64(len(content))); err != nil {
		t.Fatal(err)
	}
	conn.Write(wire.AppendData(nil, 0, content))
	wire.WriteControl(conn, wire.TypeDone, wire.Done{Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])})
	frame, err := c.frames.Next()
	if err != nil || frame.Type != wire.TypeResult {
		t.Fatalf("got %v, %v; want RESULT", frame.Type, err)
	}
	// The connection ends without the sender saying it heard.
	conn.Close()
	eventually(t, "the receiver to finish with the connection", func() bool {
		a := receiver.Activity()
		return a.Delivered && a.Open == 0
	})
	if receiver.Activity().Acknowledged {
		t.Fatal("a connection that just ended was taken for the sender having heard")
	}
}

func TestReachAndAbandon(t *testing.T) {
	final := filepath.Join(t.TempDir(), "f.bin")
	addr, receiver := startFileReceiver(t, final, false)

	if err := Reach(addr, "not the secret", 5*time.Second); !errors.Is(err, secure.ErrRefused) {
		t.Fatalf("Reach with the wrong secret: %v", err)
	}
	if err := Abandon(addr, "not the secret", "x", 5*time.Second); !errors.Is(err, secure.ErrRefused) {
		t.Fatalf("Abandon with the wrong secret: %v", err)
	}
	if err := Reach(addr, testToken, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the visit to be over", func() bool {
		a := receiver.Activity()
		return a.Open == 0 && !a.Last.IsZero()
	})
	if a := receiver.Activity(); a.Abandoned || a.Delivered {
		t.Fatalf("after a visit: %+v", a)
	}
	if err := Abandon(addr, testToken, "interrupted", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the receiver to hear the sender has given up", func() bool {
		return receiver.Activity().Abandoned
	})

	// Nobody is listening: an error, promptly.
	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := listener.Addr().String()
	listener.Close()
	if err := Reach(dead, testToken, 2*time.Second); err == nil {
		t.Fatal("Reach to a closed port succeeded")
	}
}

// Two receiver processes given the same file (one left over from an
// earlier run, say) never write it at the same time.
func TestTwoReceiversDoNotWriteOneFile(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("file locks are only taken on Linux")
	}
	final := filepath.Join(t.TempDir(), "f.bin")
	first, _ := startFileReceiver(t, final, false)
	second, _ := startFileReceiver(t, final, false)

	a := dialRaw(t, first)
	if err := a.hello("f.bin", 100); err != nil {
		t.Fatal(err)
	}
	_, err := dialRaw(t, second).offer(wire.Hello{Version: wire.Version, Name: "f.bin", Size: 100})
	var remote *wire.RemoteError
	if !errors.As(err, &remote) || remote.Code != wire.CodeBusy {
		t.Fatalf("the second receiver answered %v, want busy", err)
	}
	// Once the first lets go, the second may have it.
	a.conn.Close()
	eventually(t, "the second receiver to get the file", func() bool {
		_, err := dialRaw(t, second).offer(wire.Hello{Version: wire.Version, Name: "f.bin", Size: 100})
		return err == nil
	})
}

func TestResolveDestination(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "models"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	cases := []struct{ dest, want string }{
		{"", filepath.Join(home, "a.bin")},
		{".", filepath.Join(home, "a.bin")},
		{"b.bin", filepath.Join(home, "b.bin")},
		{"models", filepath.Join(home, "models", "a.bin")}, // a directory that exists
		{"models/", filepath.Join(home, "models", "a.bin")},
		{"new/", filepath.Join(home, "new", "a.bin")}, // said to be a directory
		{"models/b.bin", filepath.Join(home, "models", "b.bin")},
		{"~", filepath.Join(home, "a.bin")},
		{"~/b.bin", filepath.Join(home, "b.bin")},
		{"~/models/", filepath.Join(home, "models", "a.bin")},
		{other, filepath.Join(other, "a.bin")},
		{other + "/b.bin", filepath.Join(other, "b.bin")},
		{"models/../c.bin", filepath.Join(home, "c.bin")},
		{"-rf", filepath.Join(home, "-rf")},
		{"it's; $(odd) `name`", filepath.Join(home, "it's; $(odd) `name`")},
	}
	for _, tc := range cases {
		got, err := ResolveDestination(tc.dest, "a.bin", home, home)
		if err != nil || got != tc.want {
			t.Errorf("ResolveDestination(%q) = %q, %v; want %q", tc.dest, got, err, tc.want)
		}
	}
	for _, name := range []string{"", ".", "..", "a/b", "a\x00b", "\xff"} {
		if _, err := ResolveDestination("", name, home, home); err == nil {
			t.Errorf("file name %q was accepted", name)
		}
	}
	for _, dest := range []string{"x" + PartialSuffix, "a\x00b"} {
		if _, err := ResolveDestination(dest, "a.bin", home, home); err == nil {
			t.Errorf("destination %q was accepted", dest)
		}
	}
}

func TestCheckDestination(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "f.bin")

	if err := CheckDestination(filepath.Join(dir, "nowhere", "f.bin"), false); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("a missing directory: %v", err)
	}
	if err := CheckDestination(final, false); err != nil {
		t.Fatal(err)
	}
	// It leaves an empty partial file, which is taken away again if never
	// used and kept if it holds anything.
	if !exists(final + PartialSuffix) {
		t.Fatal("no partial file was made")
	}
	RemoveEmptyPartial(final)
	if exists(final + PartialSuffix) {
		t.Fatal("the unused partial file was left behind")
	}
	os.WriteFile(final+PartialSuffix, []byte("part of an upload"), 0o644)
	if err := CheckDestination(final, false); err != nil {
		t.Fatal(err)
	}
	RemoveEmptyPartial(final)
	if got, _ := os.ReadFile(final + PartialSuffix); string(got) != "part of an upload" {
		t.Fatal("a partial file with data in it was touched")
	}

	os.WriteFile(final, []byte("here already"), 0o644)
	if err := CheckDestination(final, false); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("an existing file: %v", err)
	}
	if err := CheckDestination(final, true); err != nil {
		t.Errorf("an existing file with overwrite: %v", err)
	}
	if runtime.GOOS != "windows" && os.Getuid() != 0 {
		locked := filepath.Join(dir, "locked")
		os.Mkdir(locked, 0o555)
		if err := CheckDestination(filepath.Join(locked, "f.bin"), false); err == nil || !strings.Contains(err.Error(), "cannot write") {
			t.Errorf("a directory that cannot be written: %v", err)
		}
	}
}

func TestCheckCongestion(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	if err := CheckCongestion("reno"); err != nil {
		t.Errorf("reno, which every kernel has: %v", err)
	}
	if err := CheckCongestion("nosuchthing"); err == nil {
		t.Error("an algorithm that does not exist was accepted")
	}
	// What is asked for is what the connection runs, and the result says so.
	addr, _ := startReceiver(t, false)
	src, _ := randomFile(t, 50_000)
	res, err := Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "cc.bin", Congestion: "reno"})
	if err != nil || res.Congestion != "reno" {
		t.Fatalf("got %v, congestion %q; want reno", err, res.Congestion)
	}
	_, err = Send(SendOptions{Addr: addr, Token: testToken, LocalPath: src, RemoteName: "cc2.bin", Congestion: "nosuchthing"})
	if err == nil || retryable(err) {
		t.Fatalf("an algorithm the kernel lacks: %v", err)
	}
}

// countingConn notes the size of every write that reaches the socket.
type countingConn struct {
	net.Conn
	mu     sync.Mutex
	writes []int
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.writes = append(c.writes, len(p))
	c.mu.Unlock()
	return c.Conn.Write(p)
}

// Encryption adds a few bytes to every write. The pacer allows for them, so
// that what reaches the socket is still whole packets: a full packet never
// has a sliver trailing behind it.
func TestPacedWritesAreWholePacketsOnTheWire(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	id, err := secure.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan []byte, 1)
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		defer raw.Close()
		conn, err := secure.Server(raw, id, []byte(testToken), 5*time.Second)
		if err != nil {
			return
		}
		got, _ := io.ReadAll(conn)
		received <- got
	}()
	raw, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	counted := &countingConn{Conn: raw}
	conn, err := secure.Client(counted, []byte(testToken), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	const packet, rate = 1448, 40_000_000
	out, err := newPacedWriter(conn, raw.(*net.TCPConn), rate, PacingUser, DefaultBucketDepth)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	// Loopback's packets are huge; pretend they are an ordinary link's.
	out.quantum = packet
	out.SetRate(rate)
	counted.mu.Lock()
	counted.writes = nil // the handshake is not paced
	counted.mu.Unlock()

	sent := make([]byte, 700_001)
	for i := range sent {
		sent[i] = byte(i * 7)
	}
	for at := 0; at < len(sent); at += 65_549 {
		if _, err := out.Write(sent[at:min(at+65_549, len(sent))]); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := <-received; !bytes.Equal(got, sent) {
		t.Fatalf("%d bytes arrived, %d were sent, or they differ", len(got), len(sent))
	}

	// A write to the socket is one encrypted record. A record that is not
	// of the largest size is the last of its hand-off, so the bytes handed
	// off up to there must come to a whole number of packets. (The last
	// two writes are the final short packet and the closing alert.)
	counted.mu.Lock()
	defer counted.mu.Unlock()
	const fullRecord = secure.MaxPlaintext + secure.RecordOverhead
	data := counted.writes[:len(counted.writes)-1]
	total, checked := 0, 0
	for i, n := range data {
		total += n
		if n == fullRecord || i == len(data)-1 {
			continue
		}
		checked++
		if total%packet != 0 {
			t.Fatalf("write %d of %d bytes ends %d bytes into a packet", i, n, total%packet)
		}
	}
	if checked < 20 {
		t.Fatalf("only %d paced hand-offs seen in %v", checked, counted.writes)
	}
	// And the sums the pacer does are the sums encryption does: every
	// record costs exactly its overhead.
	if want := len(sent) + secure.RecordOverhead*len(data); total != want {
		t.Fatalf("%d bytes on the wire in %d records for %d sent; expected %d", total, len(data), len(sent), want)
	}
}

func TestRecordSums(t *testing.T) {
	w := &pacedWriter{recordPlain: secure.MaxPlaintext, recordExtra: secure.RecordOverhead}
	for _, n := range []uint64{0, 1, 100, 16383, 16384, 16385, 32768, 32769, 1 << 20} {
		records := (n + secure.MaxPlaintext - 1) / secure.MaxPlaintext
		if got := w.onWire(n); got != n+records*secure.RecordOverhead {
			t.Errorf("onWire(%d) = %d", n, got)
		}
	}
	// What fits never comes to more than the room given, and wastes at
	// most one record's extra bytes of it.
	for wire := uint64(23); wire < 70_000; wire++ {
		n := w.fitting(wire)
		if used := w.onWire(n); used > wire || used+secure.RecordOverhead < wire {
			t.Fatalf("fitting(%d) = %d, which is %d on the wire", wire, n, used)
		}
	}
	plain := &pacedWriter{}
	if plain.onWire(1000) != 1000 || plain.fitting(1000) != 1000 {
		t.Error("a plain connection adds nothing")
	}
}
