//go:build !windows

package console

import "os"

// EnableANSI reports whether f, a terminal, obeys ANSI escape codes. Away
// from Windows every terminal worth the name does, except one that says it
// does not.
func EnableANSI(f *os.File) bool {
	return os.Getenv("TERM") != "dumb"
}
