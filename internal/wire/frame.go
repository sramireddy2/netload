// Package wire is netload's wire protocol: what the sender and receiver say
// to each other over one encrypted connection. By the time the first frame
// is sent, the two ends have proved to each other that they hold the same
// secret (package secure); nothing here is ever sent in the clear.
//
// Everything is a frame:
//
//	+--------+----------------+---------------------+
//	| type   | payload length | payload             |
//	| 1 byte | 4 bytes, BE    | length bytes        |
//	+--------+----------------+---------------------+
//
// Control frames (HELLO, ACCEPT, START, DONE, RESULT, BYE, ERROR) carry JSON.
// DATA frames carry an 8-byte big-endian file offset followed by raw file
// bytes.
//
// One transfer:
//
//	sender   -> HELLO   version, file name, size, whether it may resume
//	receiver -> ACCEPT  how much of the file it already holds and the SHA-256
//	                    of those bytes; a session for echo probes
//	sender   -> START   the offset the data will begin at: the receiver's, if
//	                    the sender's own file begins with the same bytes, or 0
//	sender   -> DATA    (repeated)
//	sender   -> DONE    total size, SHA-256 of the whole file
//	receiver -> RESULT  verified or not
//	sender   -> BYE     the verdict was heard
//
// BYE costs nothing and settles one thing: a receiver that does not get it
// cannot tell a sender that heard the verdict and left from a connection
// that broke with the verdict still on its way, and keeps the answer ready
// for a sender that comes back to ask.
//
// Either side may send ERROR instead of its next message and close.
//
// Resuming rests on proof, not on names or dates: the receiver says what it
// holds, and the sender continues only if its own file starts with exactly
// those bytes. Anything else starts again from the beginning.
package wire

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
)

const (
	// Version is the protocol version sent in HELLO. Version 2 added START
	// and resuming. Version 3 is always encrypted: the token left HELLO, and
	// is proved rather than sent.
	Version = 3

	// HeaderLen is the size of the type and length that start every frame.
	HeaderLen = 5

	// DataChunk is how many file bytes the sender puts in one DATA frame.
	DataChunk = 64 << 10

	dataOffsetLen = 8

	// Largest payloads a reader accepts, so a bad peer cannot make it
	// allocate without bound.
	MaxControlPayload = 64 << 10
	MaxDataPayload    = dataOffsetLen + (1 << 20)
)

// Type identifies a frame.
type Type uint8

const (
	TypeHello Type = iota + 1
	TypeAccept
	TypeData
	TypeDone
	TypeResult
	TypeError
	TypeStart
	TypeBye
)

func (t Type) String() string {
	switch t {
	case TypeHello:
		return "HELLO"
	case TypeAccept:
		return "ACCEPT"
	case TypeData:
		return "DATA"
	case TypeDone:
		return "DONE"
	case TypeResult:
		return "RESULT"
	case TypeError:
		return "ERROR"
	case TypeStart:
		return "START"
	case TypeBye:
		return "BYE"
	}
	return fmt.Sprintf("type %d", uint8(t))
}

func maxPayload(t Type) (int, bool) {
	switch t {
	case TypeData:
		return MaxDataPayload, true
	case TypeHello, TypeAccept, TypeDone, TypeResult, TypeError, TypeStart, TypeBye:
		return MaxControlPayload, true
	}
	return 0, false
}

// Hello opens a transfer.
type Hello struct {
	Version int `json:"version"`
	// Name is where to store the file, relative to the receiver's root
	// directory, with forward slashes. A receiver started for one file
	// stores it where it was started for, whatever this says.
	Name string `json:"name"`
	Size int64  `json:"size"`
	// Resume says the sender is willing to continue a partial file the
	// receiver already holds under this name. Without it the receiver starts
	// the file afresh.
	Resume bool `json:"resume,omitempty"`
	// Transfer identifies one run of the sending command, so that when it
	// reconnects the receiver knows it is the same upload coming back and
	// lets it take over from its own dead connection. Random; optional.
	Transfer string `json:"transfer,omitempty"`
}

// Accept tells the sender what the receiver already holds: the first Offset
// bytes of a file, whose SHA-256 is PrefixSHA256 (absent when Offset is 0).
//
// If the receiver runs an echo responder it also offers a probe session: a
// random ID the sender must put in its UDP probes, and the UDP port to send
// them to (on the same host). The probes are signed with a key both ends
// derive from this connection, which is not sent. Both fields are absent if
// the receiver has no responder.
type Accept struct {
	Offset       int64  `json:"offset"`
	PrefixSHA256 string `json:"prefix_sha256,omitempty"`
	ProbeSession string `json:"probe_session,omitempty"`
	ProbePort    int    `json:"probe_port,omitempty"`
}

// Start says where the data will begin: Accept's offset, or 0 to send the
// whole file again.
type Start struct {
	Offset int64 `json:"offset"`
}

// Done ends the data and says what the receiver should now have.
type Done struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Result is the receiver's verdict.
type Result struct {
	OK      bool   `json:"ok"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Message string `json:"message,omitempty"`
}

// Bye says the sender has read the receiver's verdict. It carries nothing.
type Bye struct{}

// CodeBusy marks an ERROR that will pass on its own: another transfer to
// the same name is in progress.
const CodeBusy = "busy"

// CodeAbandon marks an ERROR a sender opens a connection just to send: it
// has given up for good and will not be back. A receiver that was started
// for that one sender has nothing left to wait for.
const CodeAbandon = "abandon"

// Error reports why a side is giving up. Code is empty, or one of the Code
// constants when the reason is one a program may want to act on.
type Error struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

// RemoteError is an ERROR frame received from the other side.
type RemoteError struct {
	Message string
	Code    string
}

func (e *RemoteError) Error() string { return "remote: " + e.Message }

// WriteControl writes one control frame carrying msg as JSON, in a single
// Write call.
func WriteControl(w io.Writer, t Type, msg any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(body) > MaxControlPayload {
		return fmt.Errorf("wire: %v payload of %d bytes is too large", t, len(body))
	}
	buf := make([]byte, HeaderLen, HeaderLen+len(body))
	buf[0] = byte(t)
	binary.BigEndian.PutUint32(buf[1:], uint32(len(body)))
	_, err = w.Write(append(buf, body...))
	return err
}

// AppendData appends a complete DATA frame for data at the given file offset.
func AppendData(dst []byte, offset uint64, data []byte) []byte {
	dst = append(dst, byte(TypeData))
	dst = binary.BigEndian.AppendUint32(dst, uint32(dataOffsetLen+len(data)))
	dst = binary.BigEndian.AppendUint64(dst, offset)
	return append(dst, data...)
}

// Frame is one received frame. Payload is only valid until the next call to
// Reader.Next.
type Frame struct {
	Type    Type
	Payload []byte
}

// Reader reads frames from a stream.
type Reader struct {
	r   io.Reader
	hdr [HeaderLen]byte
	buf []byte
}

func NewReader(r io.Reader) *Reader { return &Reader{r: r} }

// Next reads one frame. It returns io.EOF if the stream ends cleanly between
// frames and io.ErrUnexpectedEOF if it ends inside one.
func (r *Reader) Next() (Frame, error) {
	if _, err := io.ReadFull(r.r, r.hdr[:]); err != nil {
		return Frame{}, err
	}
	t := Type(r.hdr[0])
	n := int(binary.BigEndian.Uint32(r.hdr[1:]))
	limit, known := maxPayload(t)
	if !known {
		return Frame{}, fmt.Errorf("wire: unknown frame %v", t)
	}
	if n > limit {
		return Frame{}, fmt.Errorf("wire: %v payload of %d bytes exceeds the %d-byte limit", t, n, limit)
	}
	if cap(r.buf) < n {
		r.buf = make([]byte, n)
	}
	r.buf = r.buf[:n]
	if _, err := io.ReadFull(r.r, r.buf); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return Frame{}, err
	}
	return Frame{Type: t, Payload: r.buf}, nil
}

// Control decodes a control frame of the wanted type into msg. If the frame
// is an ERROR, it returns it as a *RemoteError.
func (f Frame) Control(want Type, msg any) error {
	if f.Type == TypeError && want != TypeError {
		var e Error
		if err := json.Unmarshal(f.Payload, &e); err != nil {
			return fmt.Errorf("wire: malformed ERROR frame: %w", err)
		}
		return &RemoteError{Message: e.Message, Code: e.Code}
	}
	if f.Type != want {
		return fmt.Errorf("wire: got %v, expected %v", f.Type, want)
	}
	if err := json.Unmarshal(f.Payload, msg); err != nil {
		return fmt.Errorf("wire: malformed %v frame: %w", f.Type, err)
	}
	return nil
}

// Data splits a DATA frame into its file offset and bytes.
func (f Frame) Data() (offset uint64, data []byte, err error) {
	if f.Type != TypeData {
		return 0, nil, fmt.Errorf("wire: got %v, expected DATA", f.Type)
	}
	if len(f.Payload) < dataOffsetLen {
		return 0, nil, fmt.Errorf("wire: DATA frame of %d bytes is too short", len(f.Payload))
	}
	return binary.BigEndian.Uint64(f.Payload), f.Payload[dataOffsetLen:], nil
}
