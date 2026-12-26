//go:build linux

package transfer

import (
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// SO_MAX_PACING_RATE as defined on x86 and ARM (asm-generic/socket.h).
const soMaxPacingRate = 0x2f

// tcpMSS returns the connection's maximum segment size: the payload bytes in
// one full packet.
func tcpMSS(c *net.TCPConn) int {
	raw, err := c.SyscallConn()
	if err != nil {
		return defaultMSS
	}
	mss := 0
	raw.Control(func(fd uintptr) {
		if v, err := syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_MAXSEG); err == nil {
			mss = v
		}
	})
	if mss < 256 || mss > 65535 {
		return defaultMSS
	}
	return mss
}

// setMaxPacingRate asks the kernel to space this connection's packets so that
// it sends no faster than bytesPerSec.
func setMaxPacingRate(c *net.TCPConn, bytesPerSec uint64) error {
	const highest = 1<<32 - 2 // the option is an unsigned 32-bit value; all ones means unlimited
	if bytesPerSec > highest {
		bytesPerSec = highest
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var setErr error
	err = raw.Control(func(fd uintptr) {
		setErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soMaxPacingRate, int(int32(uint32(bytesPerSec))))
	})
	if err != nil {
		return err
	}
	return setErr
}

// setUserTimeout makes the kernel give the connection up when data it has
// sent stays unacknowledged for this long (TCP_USER_TIMEOUT). Without it a
// path that dies silently is only noticed after many minutes of retries.
func setUserTimeout(c *net.TCPConn, d time.Duration) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var setErr error
	err = raw.Control(func(fd uintptr) {
		setErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
	})
	if err != nil {
		return err
	}
	return setErr
}

// setCongestion asks for a congestion control algorithm on this connection.
// A process without privileges may pick any algorithm the administrator has
// allowed (net.ipv4.tcp_allowed_congestion_control).
func setCongestion(c *net.TCPConn, name string) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	return setCongestionOn(raw, name)
}

func setCongestionOn(raw syscall.RawConn, name string) error {
	var setErr error
	err := raw.Control(func(fd uintptr) {
		setErr = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, name)
	})
	if err != nil {
		return err
	}
	switch {
	case errors.Is(setErr, unix.ENOENT):
		return errors.New("this kernel does not have it (is its module loaded?)")
	case errors.Is(setErr, unix.EPERM):
		return errors.New("this system does not allow it without privileges (see net.ipv4.tcp_allowed_congestion_control)")
	}
	return setErr
}

// congestion reports the connection's congestion control algorithm, or ""
// if it cannot be read.
func congestion(c *net.TCPConn) string {
	raw, err := c.SyscallConn()
	if err != nil {
		return ""
	}
	name := ""
	raw.Control(func(fd uintptr) {
		if v, err := unix.GetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION); err == nil {
			name = strings.TrimRight(v, "\x00")
		}
	})
	return name
}

// lockFile takes a lock on an open file that lasts until it is closed, and
// reports false if another process already holds one.
func lockFile(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// openPartial opens a partial file for reading and writing, creating it if
// it is not there, and refusing to follow a symbolic link at that name.
func openPartial(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
}
