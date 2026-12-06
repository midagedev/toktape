//go:build windows

package main

import (
	"os"

	"github.com/charmbracelet/x/term"
)

// foregroundTTY is no terminal on Windows (recgap6, 2026-12-06). There is no
// /dev/tty to open and no foreground process group to ask, so the two callers,
// publish's first-run question and the clipboard's OSC 52 write, take their
// no-terminal branch: publish names --yes, the clipboard says it is not reached.
// It used to open "/dev/tty" to find that out. A console's CONIN$ and CONOUT$
// could answer both; that is a feature of its own, not this stub's.
func foregroundTTY() (*os.File, bool) { return nil, false }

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
