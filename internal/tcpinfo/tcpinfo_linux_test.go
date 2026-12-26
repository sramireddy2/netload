//go:build linux

package tcpinfo

import (
	"io"
	"net"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The app-limited flag is read by byte offset, so pin the layout it relies on.
func TestStructLayout(t *testing.T) {
	var info unix.TCPInfo
	if off := unsafe.Offsetof(info.Rto); off != 8 {
		t.Fatalf("TCPInfo.Rto is at offset %d, want 8: the flag byte before it has moved", off)
	}
	info = unix.TCPInfo{}
	if appLimited(&info) {
		t.Fatal("zeroed struct reads as app-limited")
	}
	(*[8]byte)(unsafe.Pointer(&info))[7] = 1
	if !appLimited(&info) {
		t.Fatal("flag bit set but not read")
	}
}

func TestReadOnLoopback(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.Copy(io.Discard, conn)
	}()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tcp := conn.(*net.TCPConn)

	payload := make([]byte, 256<<10)
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	// Wait for the peer to acknowledge everything.
	var s Sample
	deadline := time.Now().Add(5 * time.Second)
	for {
		if s, err = Read(tcp); err != nil {
			t.Fatal(err)
		}
		if s.BytesAcked >= uint64(len(payload)) || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if s.BytesAcked < uint64(len(payload)) {
		t.Fatalf("only %d of %d bytes acknowledged", s.BytesAcked, len(payload))
	}
	if s.BytesSent < uint64(len(payload)) {
		t.Errorf("BytesSent = %d, want at least %d", s.BytesSent, len(payload))
	}
	if s.RTT <= 0 || s.RTT > time.Second {
		t.Errorf("RTT = %v on loopback", s.RTT)
	}
	if s.MinRTT <= 0 || s.MinRTT > s.RTT+s.RTTVar+time.Second {
		t.Errorf("MinRTT = %v (RTT %v)", s.MinRTT, s.RTT)
	}
	if s.Delivered == 0 || s.Cwnd == 0 {
		t.Errorf("Delivered = %d, Cwnd = %d, want both non-zero", s.Delivered, s.Cwnd)
	}
	if s.NotSent != 0 || s.Unacked != 0 {
		t.Errorf("NotSent = %d, Unacked = %d after everything was acknowledged", s.NotSent, s.Unacked)
	}
	if s.DeliveryRate == 0 {
		t.Error("DeliveryRate = 0 after sending 256 KB")
	}
}
