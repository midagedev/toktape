//go:build !windows

package main

import (
	"os"
	osexec "os/exec"
	"syscall"
	"testing"
)

// openPTY opens a pseudo-terminal pair for a test that needs a real terminal
// (recgap6, 2026-12-06): master is the end the test holds (the user's side of
// the terminal: it types, and closing it is the hangup), slave is what a child
// is given as its stdin and stdout. This file builds on darwin and linux only,
// where a missing pty fails the test: a skip would leave the hangup path
// untested while the suite reads green. The master is closed by the test's
// cleanup if it is still open.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("no pty (darwin and linux have them; a sandbox without /dev/ptmx cannot run this test): %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	name, err := unlockPTY(m)
	if err != nil {
		t.Fatalf("no pty (darwin and linux have them; a sandbox without /dev/ptmx cannot run this test): %v", err)
	}
	s, err := os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("opening the slave %s: %v", name, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return m, s
}

// ptyChild makes cmd a session leader whose controlling terminal is its stdin,
// which the caller has set to the pty's slave: the shape of a login shell over
// ssh, and the one whose master going away is SIGHUP to the child. Fd 0 is the
// child's, as Ctty counts it.
func ptyChild(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
}
