package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestControlRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Hello{Version: Version, Name: "models/a.bin", Size: 12345, Transfer: "run"}
	if err := WriteControl(&buf, TypeHello, in); err != nil {
		t.Fatal(err)
	}
	f, err := NewReader(&buf).Next()
	if err != nil {
		t.Fatal(err)
	}
	var out Hello
	if err := f.Control(TypeHello, &out); err != nil {
		t.Fatal(err)
	}
	if out != in {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestResumeFramesRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	accept := Accept{Offset: 1 << 33, PrefixSHA256: "ab12", ProbeSession: "s", ProbePort: 7420}
	start := Start{Offset: 1 << 33}
	refusal := Error{Message: "a transfer is already in progress", Code: CodeBusy}
	for _, frame := range []struct {
		t   Type
		msg any
	}{{TypeAccept, accept}, {TypeStart, start}, {TypeError, refusal}} {
		if err := WriteControl(&buf, frame.t, frame.msg); err != nil {
			t.Fatal(err)
		}
	}
	r := NewReader(&buf)
	var gotAccept Accept
	if f, err := r.Next(); err != nil || f.Control(TypeAccept, &gotAccept) != nil || gotAccept != accept {
		t.Fatalf("ACCEPT came back as %+v (%v)", gotAccept, err)
	}
	var gotStart Start
	if f, err := r.Next(); err != nil || f.Type.String() != "START" || f.Control(TypeStart, &gotStart) != nil || gotStart != start {
		t.Fatalf("START came back as %+v (%v)", gotStart, err)
	}
	f, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	var remote *RemoteError
	if err := f.Control(TypeStart, &gotStart); !errors.As(err, &remote) || remote.Code != CodeBusy || remote.Message != refusal.Message {
		t.Fatalf("ERROR came back as %v", err)
	}
}

func TestDataRoundTrip(t *testing.T) {
	payload := []byte("some file bytes")
	frame := AppendData(nil, 1<<40, payload)
	if len(frame) != HeaderLen+8+len(payload) {
		t.Fatalf("frame is %d bytes", len(frame))
	}
	r := NewReader(bytes.NewReader(frame))
	f, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	off, data, err := f.Data()
	if err != nil {
		t.Fatal(err)
	}
	if off != 1<<40 || !bytes.Equal(data, payload) {
		t.Fatalf("got offset %d data %q", off, data)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("after the last frame: got %v, want io.EOF", err)
	}
}

func TestErrorFrameSurfacesAsRemoteError(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteControl(&buf, TypeError, Error{Message: "bad token"}); err != nil {
		t.Fatal(err)
	}
	f, err := NewReader(&buf).Next()
	if err != nil {
		t.Fatal(err)
	}
	var acc Accept
	err = f.Control(TypeAccept, &acc)
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.Message != "bad token" {
		t.Fatalf("got %v, want RemoteError(bad token)", err)
	}
}

func TestReaderRejectsBadFrames(t *testing.T) {
	header := func(typ byte, n uint32) []byte {
		b := []byte{typ, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(b[1:], n)
		return b
	}
	cases := []struct {
		name  string
		input []byte
		want  string
	}{
		{"unknown type", header(99, 0), "unknown frame"},
		{"type zero", header(0, 0), "unknown frame"},
		{"oversized control", header(byte(TypeHello), MaxControlPayload+1), "exceeds"},
		{"oversized data", header(byte(TypeData), MaxDataPayload+1), "exceeds"},
		{"huge length", header(byte(TypeData), 0xFFFFFFFF), "exceeds"},
	}
	for _, c := range cases {
		_, err := NewReader(bytes.NewReader(c.input)).Next()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want error containing %q", c.name, err, c.want)
		}
	}

	// A stream cut inside a frame is not a clean end.
	cut := AppendData(nil, 0, []byte("0123456789"))[:HeaderLen+10]
	if _, err := NewReader(bytes.NewReader(cut)).Next(); err != io.ErrUnexpectedEOF {
		t.Errorf("truncated payload: got %v, want io.ErrUnexpectedEOF", err)
	}
	if _, err := NewReader(bytes.NewReader(cut[:3])).Next(); err != io.ErrUnexpectedEOF {
		t.Errorf("truncated header: got %v, want io.ErrUnexpectedEOF", err)
	}

	// A DATA frame too short to hold an offset.
	short := append(header(byte(TypeData), 4), 1, 2, 3, 4)
	f, err := NewReader(bytes.NewReader(short)).Next()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Data(); err == nil {
		t.Error("short DATA frame: expected an error")
	}
}

func TestControlTypeMismatch(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteControl(&buf, TypeDone, Done{Size: 1}); err != nil {
		t.Fatal(err)
	}
	f, _ := NewReader(&buf).Next()
	var acc Accept
	if err := f.Control(TypeAccept, &acc); err == nil || !strings.Contains(err.Error(), "expected ACCEPT") {
		t.Fatalf("got %v, want a type mismatch error", err)
	}
}
