//go:build !linux

package telemetry

// MonotonicNs is unavailable off Linux.
func MonotonicNs() int64 { return 0 }
