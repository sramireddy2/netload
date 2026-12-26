//go:build !linux

package transfer

import (
	"errors"
	"net"
	"os"
	"syscall"
	"time"
)

func tcpMSS(*net.TCPConn) int { return defaultMSS }

func setMaxPacingRate(*net.TCPConn, uint64) error {
	return errors.New("kernel pacing is only available on Linux")
}

// setUserTimeout is only available on Linux; elsewhere the write deadline
// alone notices a stalled connection.
func setUserTimeout(*net.TCPConn, time.Duration) error { return nil }

func setCongestion(*net.TCPConn, string) error {
	return errors.New("choosing the congestion control algorithm is only available on Linux")
}

func setCongestionOn(syscall.RawConn, string) error {
	return errors.New("choosing the congestion control algorithm is only available on Linux")
}

func congestion(*net.TCPConn) string { return "" }

// lockFile is only available on Linux; elsewhere two receivers on one
// machine must not be given the same file.
func lockFile(*os.File) (bool, error) { return true, nil }

func openPartial(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
}
