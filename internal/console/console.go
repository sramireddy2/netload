// Package console answers the few questions netload asks about the terminal
// it is writing to: is it one, how wide is it, and will it obey the escape
// codes the dashboard is drawn with.
package console

import (
	"os"

	"golang.org/x/term"
)

// IsTerminal reports whether f is an interactive terminal rather than a
// file or a pipe.
func IsTerminal(f *os.File) bool {
	return f != nil && term.IsTerminal(int(f.Fd()))
}

// Width is the terminal's width in columns, or fallback if it cannot be
// asked.
func Width(f *os.File, fallback int) int {
	if f == nil {
		return fallback
	}
	if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
		return width
	}
	return fallback
}

// ReadSecret reads one line from the terminal f without showing it.
func ReadSecret(f *os.File) (string, error) {
	line, err := term.ReadPassword(int(f.Fd()))
	return string(line), err
}
