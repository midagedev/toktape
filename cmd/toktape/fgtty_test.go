package main

import (
	"errors"
	"os"
	"testing"
)

// The decision with the open and the group check injected. FAIL-first
// (2026-10-11): before foregroundTTY a background process group opened
// /dev/tty and stopped on SIGTTIN at the first read; the end-to-end gate is
// tools/check-no-tty-stop.py.
func TestOpenForegroundTTYDecision(t *testing.T) {
	open := func() (*os.File, error) { return os.Open(os.DevNull) }

	asked := 0
	tty, ok := openForegroundTTY(open, func(*os.File) bool { asked++; return true })
	if !ok || tty == nil || asked != 1 {
		t.Fatalf("foreground: ok=%v tty=%v asked=%d, want a terminal", ok, tty, asked)
	}
	tty.Close()

	tty, ok = openForegroundTTY(open, func(*os.File) bool { return false })
	if ok || tty != nil {
		t.Errorf("background: ok=%v tty=%v, want refusal and no file handed out", ok, tty)
	}

	tty, ok = openForegroundTTY(
		func() (*os.File, error) { return nil, errors.New("no tty") },
		func(*os.File) bool { t.Error("group asked with no terminal"); return true })
	if ok || tty != nil {
		t.Errorf("no terminal: ok=%v tty=%v, want refusal", ok, tty)
	}
}

// The keyboard question with the open and the check injected (recgap5,
// 2026-12-06): a console that opens and answers is a place to read keys from,
// and a process with no console — the open fails — or a handle that opens and
// is no console (a redirected one) is not. It is the decision Windows now asks
// with CONIN$ and GetConsoleMode (fgtty_windows.go), where it used to be a fixed
// "yes" and bubbletea's raw error was the only refusal; it runs here on any
// platform because only its two arguments are the platform's. The handle it
// opens is closed again in every case.
//
// FAIL-first: with controllingTerminalVia answering true whatever the open and
// the check say (the old Windows constant) the two refusals are red, and the
// first with them: the handle it should have asked and closed was never opened.
func TestControllingTerminalViaDecision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		open     func() (*os.File, error)
		console  bool
		want     bool
		asked    bool // the check is only asked of a handle that opened
		released bool // so is the close
	}{
		{"a console opens and answers", func() (*os.File, error) { return os.Open(os.DevNull) }, true, true, true, true},
		{"no console to open", func() (*os.File, error) { return nil, errors.New("The handle is invalid") }, true, false, false, false},
		{"a handle opens and is no console", func() (*os.File, error) { return os.Open(os.DevNull) }, false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opened *os.File
			asked := false
			got := controllingTerminalVia(
				func() (*os.File, error) {
					f, err := tc.open()
					opened = f
					return f, err
				},
				func(*os.File) bool { asked = true; return tc.console })
			if got != tc.want || asked != tc.asked {
				t.Errorf("available %v (checked %v), want %v (checked %v)", got, asked, tc.want, tc.asked)
			}
			if tc.released {
				if err := opened.Close(); !errors.Is(err, os.ErrClosed) {
					t.Errorf("the handle was left open (a second Close says %v)", err)
				}
			}
		})
	}
}
