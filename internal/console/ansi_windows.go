package console

import (
	"os"

	"golang.org/x/sys/windows"
)

// EnableANSI switches on the console's handling of ANSI escape codes and
// reports whether it worked. Older consoles cannot do it.
func EnableANSI(f *os.File) bool {
	handle := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
