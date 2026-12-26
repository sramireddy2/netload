//go:build linux

package telemetry

import "golang.org/x/sys/unix"

// MonotonicNs reads the system's CLOCK_MONOTONIC, the clock other tools on
// the same machine (Python's time.monotonic, for one) also use.
func MonotonicNs() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return ts.Nano()
}
