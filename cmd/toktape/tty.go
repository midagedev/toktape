package main

import (
	"io"
	"os"

	"github.com/charmbracelet/x/term"
)

// isTTY reports whether w is a terminal.
//
// Two decisions hang on this and they pull in opposite directions, which is
// why it is one helper and not two: a terminal gets the redrawn spinner line
// and the live screen, and everything else — a pipe, a file, a CI log — gets
// plain lines that are still readable when nothing can move. The check is the
// character-device bit rather than a dependency, because that is all either
// decision needs and it behaves the same on Linux and macOS.
func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// isTerminalFile reports whether w is a file the operating system says is a
// terminal (isatty; GetConsoleMode on Windows), which is stricter than isTTY:
// /dev/null is a character device and no terminal, and a screen drawn into it
// is drawn for no one (recgap5, 2026-12-06). It is the question for every
// screen: chat, which cannot do its job without one, and record --tui and play
// (recgap6), which would draw an alternate screen into /dev/null. isTTY stays
// the cheaper test of the two decisions in its comment (the redrawn spinner
// line, the plain lines), where a wrong "yes" costs a line of output and not a
// session.
func isTerminalFile(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(f.Fd())
}
