// Package transfer implements netload's sender and receiver.
package transfer

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"netload/internal/probe"
	"netload/internal/secure"
	"netload/internal/wire"
)

const (
	// How long a new connection has to start encryption, prove it holds the
	// secret and send a valid HELLO.
	handshakeTimeout = 15 * time.Second
	// How many connections may be part-way through that at once. Starting
	// encryption costs the receiver some work for anyone who asks; this
	// bounds it. Connections beyond the limit are closed unanswered.
	maxHandshakes = 32
	// How long the receiver waits, after giving its verdict, for the sender
	// to say it heard.
	goodbyeTimeout = 20 * time.Second
	// How long a transfer may go without a single byte arriving.
	idleTimeout = 60 * time.Second
	// How long a reconnecting sender waits for its own dead connection to
	// let go of the file.
	takeoverTimeout = 10 * time.Second
	// How many interrupted or just-finished transfers are remembered.
	rememberedTransfers = 64
)

// hashAllowance is how long either side may take to read and hash the first
// n bytes of a file before the other gives up waiting: generous, because a
// slow disk under load reads far slower than a hash runs.
func hashAllowance(n int64) time.Duration {
	const slowestBytesPerSec = 20 << 20
	return 30*time.Second + time.Duration(float64(max(n, 0))/slowestBytesPerSec*float64(time.Second))
}

// Receiver accepts files into one directory.
//
// It is a network service that writes files, so it is deliberately strict:
// every connection is encrypted and must prove it holds the receiver's
// secret before it is told or asked anything; every file is confined to the
// root directory; a file is written under a temporary name until the whole
// of it has been verified; and by default an existing file is not replaced.
//
// An interrupted transfer leaves its partial file behind, and the next
// transfer to the same name may continue it. The receiver never decides that
// by itself: it tells the sender how many bytes it holds and their SHA-256,
// and continues only if the sender, having checked its own file, says so.
//
// A receiver made by NewFileReceiver takes one file only, at a path fixed
// when it was made: nothing a sender says can point it at another.
type Receiver struct {
	root      string
	fixed     string // the one destination of a single-file receiver
	secret    []byte
	identity  *secure.Identity
	overwrite bool
	// Connections that have not yet proved they hold the secret.
	handshakes chan struct{}

	// Logf, if set, receives one line per finished or failed transfer.
	Logf func(format string, args ...any)

	// Probes, if set, answers the sender's UDP echo probes. Each accepted
	// transfer is given a session that answers only probes signed with that
	// connection's key, and only until the transfer ends. Set it before
	// Serve.
	Probes *probe.Responder

	mu       sync.Mutex
	activity Activity
	active   map[string]*activeTransfer // destinations being written right now
	// The running hash of each partial file an interrupted transfer left, so
	// that a sender coming back need not wait for the file to be read again.
	// Used only if the file is still exactly as long as it was.
	saved map[string]savedHash
	// Files just moved into place, by the sending run that sent them: if
	// that run's connection died before it heard the verdict, it comes back
	// and is told again rather than refused because the file now exists.
	finished map[string]finishedTransfer
}

type activeTransfer struct {
	transfer string // the sending run's identity; may be empty
	conn     net.Conn
	done     chan struct{} // closed once the file has been let go of
}

// Activity is what a receiver has been doing, for a single-file receiver to
// decide when its work is over.
type Activity struct {
	// Open counts connections that proved they hold the secret and have not
	// ended. Last is when the latest of them began or ended; zero if there
	// has never been one.
	Open int
	Last time.Time
	// Delivered: a file has been verified and moved into place.
	// Acknowledged: and its sender is known to have heard so.
	Delivered    bool
	Acknowledged bool
	// Abandoned: a sender has said it has given up and will not be back.
	Abandoned bool
}

// Activity reports what the receiver has been doing.
func (r *Receiver) Activity() Activity {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activity
}

func (r *Receiver) noteOpen(delta int) {
	r.mu.Lock()
	r.activity.Open += delta
	r.activity.Last = time.Now()
	r.mu.Unlock()
}

// noteDelivered records that a file is in place, and whether the sender is
// known to have heard.
func (r *Receiver) noteDelivered(acknowledged bool) {
	r.mu.Lock()
	r.activity.Delivered = true
	r.activity.Acknowledged = r.activity.Acknowledged || acknowledged
	r.mu.Unlock()
}

type savedHash struct {
	size  int64
	state []byte
}

type finishedTransfer struct {
	transfer string
	size     int64
	sha256   string
}

func newReceiver(secret string, overwrite bool) (*Receiver, error) {
	if secret == "" {
		return nil, errors.New("a token is required")
	}
	// A key and certificate of this process's own: they carry the
	// encryption, and say nothing about who is there. The secret does that.
	identity, err := secure.NewIdentity()
	if err != nil {
		return nil, err
	}
	return &Receiver{secret: []byte(secret), identity: identity, overwrite: overwrite,
		handshakes: make(chan struct{}, maxHandshakes),
		active:     map[string]*activeTransfer{},
		saved:      map[string]savedHash{},
		finished:   map[string]finishedTransfer{}}, nil
}

// NewFileReceiver returns a receiver for one file, stored at path, which
// must be absolute. Whatever name a sender gives, that is where its bytes
// go. The directory must exist; the file must not, unless overwrite is set.
func NewFileReceiver(path, secret string, overwrite bool) (*Receiver, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("%q is not a clean absolute path", path)
	}
	if strings.HasSuffix(path, PartialSuffix) {
		return nil, fmt.Errorf("%q: a destination may not end in %s", path, PartialSuffix)
	}
	r, err := newReceiver(secret, overwrite)
	if err != nil {
		return nil, err
	}
	r.fixed = path
	return r, nil
}

// NewReceiver returns a receiver that stores files under root.
func NewReceiver(root, token string, overwrite bool) (*Receiver, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	r, err := newReceiver(token, overwrite)
	if err != nil {
		return nil, err
	}
	r.root = resolved
	return r, nil
}

// Serve accepts connections until the listener is closed.
func (r *Receiver) Serve(l net.Listener) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() {
			defer conn.Close()
			select {
			case r.handshakes <- struct{}{}:
			default:
				return // too many strangers at once
			}
			// Nothing is said, and nothing a peer says is looked at, until
			// the connection is encrypted and the peer has proved it holds
			// the secret.
			secured, err := secure.Server(conn, r.identity, r.secret, handshakeTimeout)
			<-r.handshakes
			if err != nil {
				r.logf("%s: turned away: %v", conn.RemoteAddr(), err)
				return
			}
			r.noteOpen(1)
			defer r.noteOpen(-1)
			summary, err := r.receive(secured, conn)
			switch {
			case err != nil:
				r.logf("%s: failed: %v", conn.RemoteAddr(), err)
			case summary != "":
				r.logf("%s: %s", conn.RemoteAddr(), summary)
			}
		}()
	}
}

func (r *Receiver) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// claim makes conn the one transfer writing to path. It fails if another
// transfer holds the file, unless that transfer is an earlier connection of
// the same sending run: then the run is reconnecting, its old connection is
// dead whether or not this side has noticed yet, and the new one takes over.
func (r *Receiver) claim(path, transfer string, conn net.Conn) (*activeTransfer, bool) {
	deadline := time.Now().Add(takeoverTimeout)
	for {
		r.mu.Lock()
		holder := r.active[path]
		if holder == nil {
			mine := &activeTransfer{transfer: transfer, conn: conn, done: make(chan struct{})}
			r.active[path] = mine
			r.mu.Unlock()
			return mine, true
		}
		r.mu.Unlock()
		if transfer == "" || subtle.ConstantTimeCompare([]byte(holder.transfer), []byte(transfer)) != 1 {
			return nil, false
		}
		holder.conn.Close()
		select {
		case <-holder.done:
		case <-time.After(time.Until(deadline)):
			return nil, false
		}
	}
}

func (r *Receiver) release(path string, mine *activeTransfer) {
	r.mu.Lock()
	if r.active[path] == mine {
		delete(r.active, path)
	}
	r.mu.Unlock()
	close(mine.done)
}

// forget drops one entry, any entry, from a full map of remembered
// transfers. They are only ever a shortcut, so losing one costs time, not
// correctness.
func forget[V any](m map[string]V) {
	if len(m) < rememberedTransfers {
		return
	}
	for key := range m {
		delete(m, key)
		return
	}
}

// saveHash remembers the running hash of an interrupted transfer's partial
// file, which holds size bytes.
func (r *Receiver) saveHash(partial string, size int64, h hash.Hash) {
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	forget(r.saved)
	r.saved[partial] = savedHash{size: size, state: state}
}

// takeHash returns the remembered hash of a partial file if the file is
// still size bytes long, and forgets it either way.
func (r *Receiver) takeHash(partial string, size int64) (hash.Hash, bool) {
	r.mu.Lock()
	entry, ok := r.saved[partial]
	delete(r.saved, partial)
	r.mu.Unlock()
	if !ok || entry.size != size {
		return nil, false
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(entry.state); err != nil {
		return nil, false
	}
	return h, true
}

// openPartialFor opens the partial file for a transfer and works out how
// much of it can be offered to the sender: all of it, if the sender is
// willing to resume and the file is no longer than the one being sent;
// otherwise none, and the file is emptied. It returns the file positioned
// after those bytes, and their running hash.
func (r *Receiver) openPartialFor(partial string, hello wire.Hello) (out *os.File, h hash.Hash, offset int64, err error) {
	if info, err := os.Lstat(partial); err == nil && !info.Mode().IsRegular() {
		return nil, nil, 0, errors.New("the partial file's name is taken by something that is not a file")
	}
	if out, err = openPartial(partial); err != nil {
		return nil, nil, 0, err
	}
	defer func() {
		if err != nil {
			out.Close()
		}
	}()
	// One writer at a time, whichever process it is in: a receiver left over
	// from an earlier run must not write alongside this one.
	if mine, err := lockFile(out); err != nil {
		return nil, nil, 0, err
	} else if !mine {
		return nil, nil, 0, errLocked
	}
	info, err := out.Stat()
	if err != nil {
		return nil, nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, 0, errors.New("the partial file's name is taken by something that is not a file")
	}
	size := info.Size()
	if !hello.Resume || size == 0 || size > hello.Size {
		r.takeHash(partial, -1)
		if err := out.Truncate(0); err != nil {
			return nil, nil, 0, err
		}
		return out, sha256.New(), 0, nil
	}
	if h, ok := r.takeHash(partial, size); ok {
		if _, err := out.Seek(size, io.SeekStart); err != nil {
			return nil, nil, 0, err
		}
		return out, h, size, nil
	}
	h = sha256.New()
	n, err := io.Copy(h, io.LimitReader(out, size))
	if err != nil {
		return nil, nil, 0, err
	}
	// Whatever was read is what is offered; the file is cut to match, in
	// case it changed length meanwhile.
	if n != size {
		if err := out.Truncate(n); err != nil {
			return nil, nil, 0, err
		}
	}
	if _, err := out.Seek(n, io.SeekStart); err != nil {
		return nil, nil, 0, err
	}
	return out, h, n, nil
}

// errLocked: another process holds the partial file.
var errLocked = errors.New("another receiver is writing to it right now")

// heardGoodbye waits for the sender to say it has read the verdict. A
// connection that just ends is not that: the verdict may still have been on
// its way.
func heardGoodbye(idle *idleReader, frames *wire.Reader) bool {
	idle.timeout = goodbyeTimeout
	frame, err := frames.Next()
	return err == nil && frame.Type == wire.TypeBye
}

// idleReader fails a read if nothing arrives within its timeout.
type idleReader struct {
	conn    net.Conn
	timeout time.Duration
}

func (r *idleReader) Read(p []byte) (int, error) {
	r.conn.SetReadDeadline(time.Now().Add(r.timeout))
	return r.conn.Read(p)
}

// receive handles one connection: one transfer. conn is the encrypted
// connection, whose other end has proved it holds the secret; raw is the
// socket underneath, which is what gets closed to stop a transfer from
// outside.
func (r *Receiver) receive(conn *secure.Conn, raw net.Conn) (summary string, err error) {
	idle := &idleReader{conn: conn, timeout: handshakeTimeout}
	frames := wire.NewReader(bufio.NewReaderSize(idle, 256<<10))

	// reject tells the sender why, then gives up.
	rejectAs := func(code, format string, args ...any) error {
		msg := fmt.Sprintf(format, args...)
		conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		wire.WriteControl(conn, wire.TypeError, wire.Error{Message: msg, Code: code})
		lingerClose(conn)
		return errors.New(msg)
	}
	reject := func(format string, args ...any) error { return rejectAs("", format, args...) }

	frame, err := frames.Next()
	if errors.Is(err, io.EOF) {
		return "", nil // it proved who it was and left: a sender checking the way is clear
	}
	if err != nil {
		return "", fmt.Errorf("reading HELLO: %w", err)
	}
	var hello wire.Hello
	if err := frame.Control(wire.TypeHello, &hello); err != nil {
		var remote *wire.RemoteError
		if errors.As(err, &remote) && remote.Code == wire.CodeAbandon {
			r.mu.Lock()
			r.activity.Abandoned = true
			r.mu.Unlock()
			return "the sender has given up: " + remote.Message, nil
		}
		return "", reject("expected a HELLO frame")
	}
	if hello.Version != wire.Version {
		return "", reject("unsupported protocol version %d (this receiver speaks %d)", hello.Version, wire.Version)
	}
	if hello.Size < 0 {
		return "", reject("negative size")
	}
	final := r.fixed
	if final == "" {
		if final, err = resolveInRoot(r.root, hello.Name); err != nil {
			return "", reject("refused name %q: %v", hello.Name, err)
		}
	} else {
		// The name is only a label here. It still ends up in messages.
		if len(hello.Name) > 4096 || !utf8.ValidString(hello.Name) {
			return "", reject("refused name")
		}
		hello.Name = filepath.Base(final)
	}
	if len(hello.Transfer) > 128 {
		return "", reject("transfer identity is too long")
	}
	mine, ok := r.claim(final, hello.Transfer, raw)
	if !ok {
		return "", rejectAs(wire.CodeBusy, "a transfer to %q is already in progress", hello.Name)
	}
	defer r.release(final, mine)
	if done, ok := r.wasFinishedBy(final, hello); ok {
		return r.confirmAgain(conn, idle, frames, hello, done, reject)
	}
	if !r.overwrite {
		if _, err := os.Lstat(final); err == nil {
			return "", reject("%q already exists", hello.Name)
		}
	}
	if r.fixed == "" {
		if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
			return "", reject("cannot create directory for %q", hello.Name)
		}
	}

	partial := final + PartialSuffix
	// Reading a large partial file takes a while; the sender allows for it.
	out, digest, received, err := r.openPartialFor(partial, hello)
	if errors.Is(err, errLocked) {
		return "", rejectAs(wire.CodeBusy, "%q: %v", hello.Name, err)
	}
	if err != nil {
		return "", reject("cannot use the partial file for %q: %v", hello.Name, err)
	}
	// An interrupted transfer leaves its partial file behind for the next
	// one to continue, and its running hash with it. A file that failed
	// verification is removed.
	removePartial, committed := false, false
	defer func() {
		out.Close()
		switch {
		case removePartial:
			os.Remove(partial)
		case !committed:
			if info, err := os.Lstat(partial); err == nil && info.Size() == received {
				r.saveHash(partial, received, digest)
			}
		}
	}()

	accept := wire.Accept{Offset: received}
	if received > 0 {
		accept.PrefixSHA256 = hex.EncodeToString(digest.Sum(nil))
	}
	if r.Probes != nil {
		// A session for this connection only, answering only probes signed
		// with the key that this connection's two ends share.
		if id, err := r.Probes.Register(probe.Key(conn.ProbeKey)); err == nil {
			defer r.Probes.Unregister(id)
			accept.ProbeSession = id.String()
			accept.ProbePort = r.Probes.Port()
		}
	}
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := wire.WriteControl(conn, wire.TypeAccept, accept); err != nil {
		return "", fmt.Errorf("sending ACCEPT: %w", err)
	}

	// The sender checks those bytes against its own file, which takes it as
	// long as it took here, and says where it will start.
	idle.timeout = hashAllowance(received)
	frame, err = frames.Next()
	if err != nil {
		return "", fmt.Errorf("%q: waiting for START: %w", hello.Name, err)
	}
	var start wire.Start
	if err := frame.Control(wire.TypeStart, &start); err != nil {
		return "", reject("expected a START frame")
	}
	switch start.Offset {
	case received:
	case 0:
		// The sender's file does not begin with what is here.
		if err := out.Truncate(0); err != nil {
			return "", reject("cannot empty the partial file for %q", hello.Name)
		}
		if _, err := out.Seek(0, io.SeekStart); err != nil {
			return "", reject("cannot empty the partial file for %q", hello.Name)
		}
		digest.Reset()
		received = 0
	default:
		return "", reject("START at offset %d: only %d or 0 is possible", start.Offset, received)
	}
	resumedFrom := received
	idle.timeout = idleTimeout

	started := time.Now()
	for {
		frame, err := frames.Next()
		if err != nil {
			return "", fmt.Errorf("%q interrupted after %d of %d bytes: %w", hello.Name, received, hello.Size, err)
		}
		switch frame.Type {
		case wire.TypeData:
			offset, data, err := frame.Data()
			if err != nil {
				return "", reject("malformed DATA frame")
			}
			if offset != uint64(received) {
				return "", reject("data out of order: offset %d, expected %d", offset, received)
			}
			if received+int64(len(data)) > hello.Size {
				return "", reject("more data than the %d bytes announced", hello.Size)
			}
			if _, err := out.Write(data); err != nil {
				return "", reject("write failed (disk full?)")
			}
			digest.Write(data)
			received += int64(len(data))

		case wire.TypeDone:
			var done wire.Done
			if err := frame.Control(wire.TypeDone, &done); err != nil {
				return "", reject("malformed DONE frame")
			}
			sum := hex.EncodeToString(digest.Sum(nil))
			result := wire.Result{Size: received, SHA256: sum}
			switch {
			case received != hello.Size || done.Size != received:
				result.Message = fmt.Sprintf("size mismatch: received %d bytes, HELLO announced %d, DONE says %d",
					received, hello.Size, done.Size)
			case !strings.EqualFold(done.SHA256, sum):
				result.Message = "checksum mismatch: the file was corrupted in transit"
			default:
				if err := r.commit(out, partial, final); err != nil {
					result.Message = fmt.Sprintf("cannot move %q into place: %v", hello.Name, err)
				}
			}
			result.OK = result.Message == ""
			removePartial, committed = !result.OK, result.OK
			if result.OK && hello.Transfer != "" {
				r.mu.Lock()
				forget(r.finished)
				r.finished[final] = finishedTransfer{transfer: hello.Transfer, size: received, sha256: sum}
				r.mu.Unlock()
			}

			conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := wire.WriteControl(conn, wire.TypeResult, result); err != nil {
				return "", fmt.Errorf("sending RESULT: %w", err)
			}
			if !result.OK {
				return "", errors.New(result.Message)
			}
			r.noteDelivered(heardGoodbye(idle, frames))
			if resumedFrom > 0 {
				return fmt.Sprintf("received %q, %d bytes (the first %d were already here) in %.1fs, verified",
					hello.Name, received, resumedFrom, time.Since(started).Seconds()), nil
			}
			return fmt.Sprintf("received %q, %d bytes in %.1fs, verified", hello.Name, received,
				time.Since(started).Seconds()), nil

		default:
			return "", reject("unexpected %v frame", frame.Type)
		}
	}
}

// wasFinishedBy reports whether the file at final was put there by an
// earlier connection of the very sending run that hello comes from.
func (r *Receiver) wasFinishedBy(final string, hello wire.Hello) (finishedTransfer, bool) {
	if hello.Transfer == "" {
		return finishedTransfer{}, false
	}
	r.mu.Lock()
	done, ok := r.finished[final]
	r.mu.Unlock()
	if !ok || done.size != hello.Size ||
		subtle.ConstantTimeCompare([]byte(done.transfer), []byte(hello.Transfer)) != 1 {
		return finishedTransfer{}, false
	}
	if info, err := os.Lstat(final); err != nil || !info.Mode().IsRegular() || info.Size() != done.size {
		return finishedTransfer{}, false
	}
	return done, true
}

// confirmAgain answers a sender whose file is already in place: it arrived
// and was verified on an earlier connection of the same run, which died
// before the verdict got back. Nothing is written; the sender is walked
// through the rest of the protocol and given the verdict again.
func (r *Receiver) confirmAgain(conn *secure.Conn, idle *idleReader, frames *wire.Reader, hello wire.Hello, done finishedTransfer,
	reject func(string, ...any) error) (string, error) {
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := wire.WriteControl(conn, wire.TypeAccept, wire.Accept{Offset: done.size, PrefixSHA256: done.sha256}); err != nil {
		return "", fmt.Errorf("sending ACCEPT: %w", err)
	}
	idle.timeout = hashAllowance(done.size)
	frame, err := frames.Next()
	if err != nil {
		return "", fmt.Errorf("%q: waiting for START: %w", hello.Name, err)
	}
	var start wire.Start
	if err := frame.Control(wire.TypeStart, &start); err != nil {
		return "", reject("expected a START frame")
	}
	if start.Offset != done.size {
		// The sender's file is no longer what it sent. The copy here stays.
		return "", reject("%q already exists", hello.Name)
	}
	if frame, err = frames.Next(); err != nil {
		return "", fmt.Errorf("%q: waiting for DONE: %w", hello.Name, err)
	}
	var finish wire.Done
	if err := frame.Control(wire.TypeDone, &finish); err != nil {
		return "", reject("expected a DONE frame")
	}
	if finish.Size != done.size || !strings.EqualFold(finish.SHA256, done.sha256) {
		return "", reject("%q already exists", hello.Name)
	}
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := wire.WriteControl(conn, wire.TypeResult, wire.Result{OK: true, Size: done.size, SHA256: done.sha256}); err != nil {
		return "", fmt.Errorf("sending RESULT: %w", err)
	}
	r.noteDelivered(heardGoodbye(idle, frames))
	return fmt.Sprintf("confirmed %q again to a sender that had lost its connection", hello.Name), nil
}

// commit makes the verified partial file durable and gives it its real name.
func (r *Receiver) commit(out *os.File, partial, final string) error {
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if r.overwrite {
		return os.Rename(partial, final)
	}
	// A hard link fails if the name is taken, so two transfers racing to the
	// same new name cannot silently replace one another.
	err := os.Link(partial, final)
	if err == nil {
		return os.Remove(partial)
	}
	if errors.Is(err, fs.ErrExist) {
		return errors.New("a file with that name appeared during the transfer")
	}
	// The filesystem has no hard links: fall back to check-then-rename.
	if _, statErr := os.Lstat(final); statErr == nil {
		return errors.New("a file with that name appeared during the transfer")
	}
	return os.Rename(partial, final)
}

// lingerClose gives the peer a moment to read what was just written before
// the connection closes. Closing with unread incoming data makes the kernel
// send a reset, which can destroy an ERROR frame still in flight.
func lingerClose(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		half.CloseWrite()
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	io.Copy(io.Discard, conn)
}
