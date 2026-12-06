//go:build windows

package main

import (
	"os"

	"github.com/charmbracelet/x/term"
)

// foregroundGroup is false on Windows: there is no process-group model, and the
// question here is not about one (see controllingTerminal).
func foregroundGroup(*os.File) bool { return false }

// openConsoleInput opens the console's input buffer the way bubbletea does when
// stdin is not a console (tty_windows.go): CONIN$. A process with no console
// attached — a service, a detached process, an ssh session without a conpty —
// has none, and bubbletea's own failure for it is a raw "could not open a new
// TTY: ..." after the session has been opened against the server (recgap5,
// 2026-12-06; the unix twin of this question was recgap4's).
func openConsoleInput() (*os.File, error) {
	return os.OpenFile("CONIN$", os.O_RDWR, 0o644)
}

// controllingTerminal says whether a console can be typed to: CONIN$ opens and
// answers GetConsoleMode, which is what term.IsTerminal asks of a handle here.
func controllingTerminal() bool {
	return controllingTerminalVia(openConsoleInput, func(f *os.File) bool { return term.IsTerminal(f.Fd()) })
}
