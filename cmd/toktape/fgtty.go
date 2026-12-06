package main

import "os"

// openForegroundTTY is the decision foregroundTTY (fgtty_unix.go) makes, with the
// open and the group check injected, so it is tested without a terminal and on
// any platform.
func openForegroundTTY(open func() (*os.File, error), foreground func(*os.File) bool) (*os.File, bool) {
	tty, err := open()
	if err != nil {
		return nil, false
	}
	if !foreground(tty) {
		tty.Close()
		return nil, false
	}
	return tty, true
}

// controllingTerminalVia says whether a person can be typed to through a
// terminal this process holds, with the open and the check injected so the
// decision runs without a terminal and on any platform (recgap5, 2026-12-06).
// controllingTerminal is it with the platform's two: /dev/tty in the foreground
// group on unix, the console's input buffer (CONIN$) answering GetConsoleMode on
// Windows. The handle is only asked and is closed again; the screen opens its
// own.
func controllingTerminalVia(open func() (*os.File, error), usable func(*os.File) bool) bool {
	tty, ok := openForegroundTTY(open, usable)
	if ok {
		tty.Close()
	}
	return ok
}
