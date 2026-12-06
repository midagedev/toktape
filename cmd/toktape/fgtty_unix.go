//go:build unix

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// foregroundTTY is the one place the program decides whether a person can be
// asked something through the controlling terminal.
//
// Opening /dev/tty is not enough: a process that has a controlling terminal
// but sits in a background process group (a script run over ssh, a job put in
// the background) opens it fine, and then the first read raises SIGTTIN and
// the first write under `tostop` raises SIGTTOU. Both stop the process, and a
// stopped process ignores TERM, so `timeout` cannot end it. The terminal is
// returned only when this process's group is the terminal's foreground group,
// so a caller that gets it can read and write without being stopped. The
// caller closes it.
func foregroundTTY() (*os.File, bool) {
	return openForegroundTTY(openDevTTY, foregroundGroup)
}

func openDevTTY() (*os.File, error) { return os.OpenFile("/dev/tty", os.O_RDWR, 0) }

// foregroundGroup reports whether this process's group is the foreground
// group of the terminal tty. An ioctl that fails is "no": the terminal could
// not say it would answer.
func foregroundGroup(tty *os.File) bool {
	pgrp, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	return err == nil && pgrp == unix.Getpgrp()
}

// controllingTerminal says whether a person can be typed to through this
// process's controlling terminal, by the rule foregroundTTY applies: /dev/tty
// opens and the process is in its foreground group.
func controllingTerminal() bool {
	return controllingTerminalVia(openDevTTY, foregroundGroup)
}
