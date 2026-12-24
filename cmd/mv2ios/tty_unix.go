//go:build linux || darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// unlimitedLineInput lets a long line be pasted into the terminal. In its
// normal line mode the terminal cuts lines off (at 4095 bytes on Linux and
// 1024 on macOS), shorter than a copied sign-in. It returns a function that
// puts the terminal back.
func unlimitedLineInput() (restore func()) {
	fd := int(os.Stdin.Fd())
	old, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return func() {} // not a terminal
	}
	raw := *old
	raw.Lflag &^= unix.ICANON
	raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
	if unix.IoctlSetTermios(fd, setTermios, &raw) != nil {
		return func() {}
	}
	return func() { unix.IoctlSetTermios(fd, setTermios, old) }
}
