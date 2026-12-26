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
	"sync/atomic"
	"testing"
	"time"

	"netload/internal/secure"
	"netload/internal/wire"
)

// sendTo uploads path as name with whatever else opts sets.
func sendTo(t *testing.T, addr, path, name string, opts SendOptions) (*SendResult, error) {
	t.Helper()
	opts.Addr, opts.Token, opts.LocalPath, opts.RemoteName = addr, testToken, path, name
	opts.Measure.NoProbes = true
	return Send(opts)
}

// arrived checks that the receiver holds exactly content under name, and no
// partial file.
func arrived(t *testing.T, root, name string, content []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("%s arrived different: %d bytes, want %d", name, len(got), len(content))
	}
	if exists(filepath.Join(root, name+PartialSuffix)) {
		t.Fatalf("%s left its partial file behind", name)
	}
}

// sendWhenFree uploads once the receiver has let go of the file: after a
// connection is cut, the receiver takes a moment to notice.
func sendWhenFree(t *testing.T, addr, path, name string, opts SendOptions) *SendResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := sendTo(t, addr, path, name, opts)
		var remote *wire.RemoteError
		if errors.As(err, &remote) && remote.Code == wire.CodeBusy && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
}

// An upload that dies part of the way through is continued by the next one.
// (The receiver remembers the running hash of what it was sent, so here it
// offers the partial file without reading it again; TestResumeDecisions
// covers a partial file it has to read.)
func TestResumeContinuesAnInterruptedTransfer(t *testing.T) {
	addr, root := startReceiver(t, false)
	path, content := randomFile(t, 1_000_000)
	const got = 300_000

	c := dialRaw(t, addr)
	if err := c.hello("big.bin", int64(len(content))); err != nil {
		t.Fatal(err)
	}
	if _, err := c.conn.Write(wire.AppendData(nil, 0, content[:got])); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the partial file to hold the bytes sent so far", func() bool {
		info, err := os.Stat(filepath.Join(root, "big.bin"+PartialSuffix))
		return err == nil && info.Size() == got
	})
	c.conn.Close()

	var events []string
	res := sendWhenFree(t, addr, path, "big.bin", SendOptions{OnEvent: func(e Event) { events = append(events, e.Text) }})
	if res.ResumedFrom != got || res.FileBytesSent != int64(len(content))-got || res.Connections != 1 {
		t.Fatalf("resumed from %d, sent %d bytes on %d connection(s); want from %d, %d bytes, 1",
			res.ResumedFrom, res.FileBytesSent, res.Connections, got, len(content)-got)
	}
	want := sha256.Sum256(content)
	if res.SHA256 != hex.EncodeToString(want[:]) {
		t.Fatal("the result's checksum is not the whole file's")
	}
	arrived(t, root, "big.bin", content)
	if text := strings.Join(events, "\n"); !strings.Contains(text, "already has") {
		t.Fatalf("events %q do not say the upload continued", events)
	}
}

func TestResumeDecisions(t *testing.T) {
	path, content := randomFile(t, 500_000)
	other := bytes.Repeat([]byte{0xAB}, 200_000)
	for _, tc := range []struct {
		name     string
		partial  []byte
		noResume bool
		from     int64
		event    string
	}{
		{name: "matching.bin", partial: content[:200_000], from: 200_000},
		{name: "different.bin", partial: other, from: 0, event: "do not match"},
		{name: "longer.bin", partial: append(append([]byte{}, content...), 1, 2, 3), from: 0},
		{name: "complete.bin", partial: content, from: 500_000},
		{name: "unwanted.bin", partial: content[:200_000], noResume: true, from: 0},
		{name: "empty.bin", partial: nil, from: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, root := startReceiver(t, false)
			if err := os.WriteFile(filepath.Join(root, tc.name+PartialSuffix), tc.partial, 0o644); err != nil {
				t.Fatal(err)
			}
			var events []string
			res, err := sendTo(t, addr, path, tc.name, SendOptions{NoResume: tc.noResume,
				OnEvent: func(e Event) { events = append(events, e.Text) }})
			if err != nil {
				t.Fatal(err)
			}
			if res.ResumedFrom != tc.from || res.FileBytesSent != int64(len(content))-tc.from {
				t.Fatalf("resumed from %d and sent %d bytes; want from %d and %d bytes",
					res.ResumedFrom, res.FileBytesSent, tc.from, int64(len(content))-tc.from)
			}
			if tc.event != "" && !strings.Contains(strings.Join(events, "\n"), tc.event) {
				t.Fatalf("events %q do not mention %q", events, tc.event)
			}
			arrived(t, root, tc.name, content)
		})
	}
}

// A sender that lies about the prefix gains nothing: the whole file is
// still checked at the end, and a file that fails is thrown away.
func TestResumingOntoTheWrongBytesIsCaughtAtTheEnd(t *testing.T) {
	addr, root := startReceiver(t, false)
	content := bytes.Repeat([]byte("right"), 20_000)
	wrong := bytes.Repeat([]byte("WRONG"), 10_000)
	partial := filepath.Join(root, "lie.bin"+PartialSuffix)
	if err := os.WriteFile(partial, wrong, 0o644); err != nil {
		t.Fatal(err)
	}
	c := dialRaw(t, addr)
	accept, err := c.offer(wire.Hello{Version: wire.Version, Name: "lie.bin", Size: int64(len(content)), Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(wrong)
	if accept.Offset != int64(len(wrong)) || accept.PrefixSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("ACCEPT %+v does not describe the partial file", accept)
	}
	c.start(accept.Offset) // "yes, my file starts like that"
	c.conn.Write(wire.AppendData(nil, uint64(accept.Offset), content[accept.Offset:]))
	whole := sha256.Sum256(content)
	wire.WriteControl(c.conn, wire.TypeDone, wire.Done{Size: int64(len(content)), SHA256: hex.EncodeToString(whole[:])})
	frame, err := c.frames.Next()
	if err != nil {
		t.Fatal(err)
	}
	var result wire.Result
	if err := frame.Control(wire.TypeResult, &result); err != nil || result.OK {
		t.Fatalf("got %+v (%v), want a checksum failure", result, err)
	}
	eventually(t, "the bad partial file to be removed", func() bool { return !exists(partial) })
	if exists(filepath.Join(root, "lie.bin")) {
		t.Fatal("a file that failed its checksum was moved into place")
	}
}

func TestPartialNameTakenBySomethingElseIsRefused(t *testing.T) {
	path, _ := randomFile(t, 10_000)

	t.Run("directory", func(t *testing.T) {
		addr, root := startReceiver(t, false)
		if err := os.Mkdir(filepath.Join(root, "d.bin"+PartialSuffix), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := sendTo(t, addr, path, "d.bin", SendOptions{}); err == nil || !strings.Contains(err.Error(), "partial file") {
			t.Fatalf("got %v, want a refusal", err)
		}
	})

	t.Run("symbolic link", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symbolic links need privileges on Windows")
		}
		addr, root := startReceiver(t, false)
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("precious"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, "l.bin"+PartialSuffix)); err != nil {
			t.Fatal(err)
		}
		if _, err := sendTo(t, addr, path, "l.bin", SendOptions{}); err == nil || !strings.Contains(err.Error(), "partial file") {
			t.Fatalf("got %v, want a refusal", err)
		}
		if got, _ := os.ReadFile(outside); string(got) != "precious" {
			t.Fatalf("a file outside the receive directory was changed to %q", got)
		}
		if exists(filepath.Join(root, "l.bin")) {
			t.Fatal("the file was received through a symbolic link")
		}
	})
}

// proxy stands between a sender and the receiver and misbehaves as told.
// handle is called for each connection, numbered from 1, with both ends.
type proxy struct {
	addr  string
	conns atomic.Int32
}

func startProxy(t *testing.T, target string, handle func(n int, client, server net.Conn)) *proxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{addr: listener.Addr().String()}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var open []net.Conn
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			mu.Lock()
			open = append(open, client, server)
			mu.Unlock()
			n := int(p.conns.Add(1))
			wg.Add(1)
			go func() {
				defer wg.Done()
				handle(n, client, server)
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		mu.Lock()
		for _, c := range open {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return p
}

// relay copies both ways until either side ends, then closes both.
func relay(client, server net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(server, client); done <- struct{}{} }()
	go func() { io.Copy(client, server); done <- struct{}{} }()
	<-done
	client.Close()
	server.Close()
	<-done
}

// useSmallHashMarks makes the sender keep its running hash every 256 kB for
// the length of a test.
func useSmallHashMarks(t *testing.T) {
	old := hashMarkEvery
	hashMarkEvery = 4 * wire.DataChunk
	t.Cleanup(func() { hashMarkEvery = old })
}

func TestReconnectContinuesAfterTheConnectionIsCut(t *testing.T) {
	useSmallHashMarks(t)
	addr, root := startReceiver(t, false)
	path, content := randomFile(t, 3_000_000)
	// The first two connections are cut part of the way through.
	p := startProxy(t, addr, func(n int, client, server net.Conn) {
		if n > 2 {
			relay(client, server)
			return
		}
		go io.Copy(client, server)
		io.CopyN(server, client, 900_000)
		time.Sleep(50 * time.Millisecond) // let the receiver write what it was given
		client.Close()
		server.Close()
	})

	var mu sync.Mutex
	var phases []Phase
	var events []string
	var last Status
	res, err := sendTo(t, p.addr, path, "flaky.bin", SendOptions{
		RetryFor: 20 * time.Second, RateBps: 60_000_000, // paced, so that little is in flight when a connection is cut
		OnStatus: func(s Status) {
			mu.Lock()
			defer mu.Unlock()
			if len(phases) == 0 || phases[len(phases)-1] != s.Phase {
				phases = append(phases, s.Phase)
			}
			last = s
		},
		OnEvent: func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e.Text)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	arrived(t, root, "flaky.bin", content)
	if res.Connections != 3 {
		t.Fatalf("used %d connections, want 3", res.Connections)
	}
	// What was sent twice is what was in flight when a connection was cut
	// (here, what the sender wrote while the proxy sat on the connection
	// before closing it): far less than the 2.6 MB that starting over twice
	// would have cost.
	if again := res.FileBytesSent - int64(len(content)); again < 0 || again > 1_200_000 {
		t.Fatalf("%d bytes were sent twice", again)
	}
	saw := func(p Phase) bool {
		for _, q := range phases {
			if q == p {
				return true
			}
		}
		return false
	}
	if !saw(PhaseSending) || !saw(PhaseReconnecting) || !saw(PhaseFinishing) {
		t.Fatalf("phases seen: %v", phases)
	}
	if last.Offset != int64(len(content)) || last.Attempt != 3 {
		t.Fatalf("last status %+v", last)
	}
	text := strings.Join(events, "\n")
	if !strings.Contains(text, "connection lost") || !strings.Contains(text, "reconnected: continuing from") {
		t.Fatalf("events:\n%s", text)
	}
}

// A path that goes silent: nothing is refused, nothing is closed, bytes
// just stop being taken. The sender must notice, reconnect, and be let back
// in by a receiver whose own end of the dead connection is still open.
func TestStalledConnectionIsReplaced(t *testing.T) {
	useSmallHashMarks(t)
	addr, root := startReceiver(t, false)
	path, content := randomFile(t, 48<<20)
	p := startProxy(t, addr, func(n int, client, server net.Conn) {
		if n > 1 {
			relay(client, server)
			return
		}
		go io.Copy(client, server)
		io.CopyN(server, client, 2<<20)
		// From here on, read nothing and close nothing.
	})
	started := time.Now()
	res, err := sendTo(t, p.addr, path, "stall.bin", SendOptions{
		RetryFor: 30 * time.Second, StallTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	arrived(t, root, "stall.bin", content)
	if res.Connections != 2 {
		t.Fatalf("used %d connections, want 2", res.Connections)
	}
	if took := time.Since(started); took > 20*time.Second {
		t.Fatalf("took %v: the stall was not noticed promptly", took)
	}
}

// The file arrives and is verified, but the connection dies before the
// verdict gets back. The sender must not be told "already exists" when it
// returns: it is the one that put the file there.
func TestVerdictLostOnTheWayBackIsGivenAgain(t *testing.T) {
	addr, root := startReceiver(t, false)
	path, content := randomFile(t, 400_000)
	p := startProxy(t, addr, func(n int, client, server net.Conn) {
		if n > 1 {
			relay(client, server)
			return
		}
		// Everything the sender says gets through. What the receiver says
		// gets through until the file is on its way: the encryption being
		// set up and ACCEPT. It says nothing more until the verdict, which
		// is swallowed. (The connection is encrypted, so all a proxy can go
		// by is how many bytes have passed.)
		var passed atomic.Int64
		go func() {
			buf := make([]byte, 32<<10)
			for {
				n, err := client.Read(buf)
				if n > 0 {
					server.Write(buf[:n])
					passed.Add(int64(n))
				}
				if err != nil {
					return
				}
			}
		}()
		buf := make([]byte, 32<<10)
		for {
			n, err := server.Read(buf)
			if n > 0 && passed.Load() < 100_000 {
				client.Write(buf[:n])
			}
			if err != nil || (n > 0 && passed.Load() >= 400_000) {
				break
			}
		}
		client.Close()
		server.Close()
	})
	res, err := sendTo(t, p.addr, path, "verdict.bin", SendOptions{RetryFor: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	arrived(t, root, "verdict.bin", content)
	if res.Connections != 2 || res.FileBytesSent != int64(len(content)) {
		t.Fatalf("used %d connections and sent %d bytes; want 2 and %d (nothing twice)",
			res.Connections, res.FileBytesSent, len(content))
	}
	// Someone else sending the same name is still refused.
	if _, err := sendTo(t, addr, path, "verdict.bin", SendOptions{}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second upload got %v, want 'already exists'", err)
	}
}

func TestGivesUpWhenTheReceiverNeverComesBack(t *testing.T) {
	addr, _ := startReceiver(t, false)
	path, _ := randomFile(t, 2_000_000)
	p := startProxy(t, addr, func(n int, client, server net.Conn) {
		if n == 1 {
			go io.Copy(client, server)
			io.CopyN(server, client, 500_000)
		}
		client.Close()
		server.Close()
	})
	started := time.Now()
	_, err := sendTo(t, p.addr, path, "gone.bin", SendOptions{RetryFor: 1500 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "gave up after") {
		t.Fatalf("got %v, want it to give up", err)
	}
	if took := time.Since(started); took < time.Second || took > 15*time.Second {
		t.Fatalf("gave up after %v, want about 1.5s", took)
	}
}

func TestWhatIsNotRetried(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{io.ErrUnexpectedEOF, true},
		{os.ErrDeadlineExceeded, true},
		{&wire.RemoteError{Message: "a transfer is already in progress", Code: wire.CodeBusy}, true},
		{permanent(secure.ErrRefused), false},
		{&wire.RemoteError{Message: "\"x\" already exists"}, false},
		{permanent(errors.New("the file shrank")), false},
	} {
		if got := retryable(tc.err); got != tc.want {
			t.Errorf("retryable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}

	// A first connection that cannot be made fails at once, however long
	// the transfer is willing to retry: nothing has ever worked, so the
	// likeliest cause is a wrong address.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := listener.Addr().String()
	listener.Close()
	path, _ := randomFile(t, 1000)
	started := time.Now()
	if _, err := sendTo(t, dead, path, "x.bin", SendOptions{RetryFor: time.Minute}); err == nil {
		t.Fatal("sending to a closed port succeeded")
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("a failed first connection took %v", took)
	}

	// So does a refusal, even after retries are allowed.
	addr, _ := startReceiver(t, false)
	started = time.Now()
	_, err = Send(SendOptions{Addr: addr, Token: "wrong", LocalPath: path, RemoteName: "x.bin", RetryFor: time.Minute})
	if !errors.Is(err, secure.ErrRefused) || time.Since(started) > 5*time.Second {
		t.Fatalf("a wrong token got %v after %v", err, time.Since(started))
	}
}

func TestHashMarks(t *testing.T) {
	useSmallHashMarks(t)
	data := make([]byte, 3*hashMarkEvery+1234)
	for i := range data {
		data[i] = byte(i * 7)
	}
	var marks hashMarks
	running := sha256.New()
	for offset := int64(0); offset < int64(len(data)); offset += wire.DataChunk {
		marks.note(offset, running)
		running.Write(data[offset:min(offset+wire.DataChunk, int64(len(data)))])
	}
	if len(marks.states) != 4 {
		t.Fatalf("%d marks, want 4", len(marks.states))
	}
	for _, offset := range []int64{0, 1, hashMarkEvery - 1, hashMarkEvery, 2*hashMarkEvery + 99, int64(len(data))} {
		h, from := marks.before(offset)
		if from > offset || offset-from >= hashMarkEvery {
			t.Fatalf("before(%d) starts at %d", offset, from)
		}
		h.Write(data[from:offset])
		want := sha256.Sum256(data[:offset])
		if !bytes.Equal(h.Sum(nil), want[:]) {
			t.Fatalf("hash up to %d, continued from the mark at %d, is wrong", offset, from)
		}
	}
	// An upload that continued a partial file has no marks before the point
	// it started at; the ones after it still work.
	var late hashMarks
	running = sha256.New()
	running.Write(data[:2*hashMarkEvery])
	late.note(2*hashMarkEvery, running)
	if h, from := late.before(hashMarkEvery + 5); from != 0 || !bytes.Equal(h.Sum(nil), sha256.New().Sum(nil)) {
		t.Fatalf("before a point with no mark under it: got a hash starting at %d", from)
	}
	h, from := late.before(2*hashMarkEvery + 77)
	h.Write(data[from : 2*hashMarkEvery+77])
	want := sha256.Sum256(data[:2*hashMarkEvery+77])
	if from != 2*hashMarkEvery || !bytes.Equal(h.Sum(nil), want[:]) {
		t.Fatalf("the hash continued from a late mark at %d is wrong", from)
	}
}
