//go:build unix

package main

import "syscall"

// detached starts a process in a session of its own: closing the terminal
// or the SSH connection it was started from does not reach it.
func detached() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
