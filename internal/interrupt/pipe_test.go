package interrupt

import (
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
)

// IsBrokenPipe is the one question the writers ask of a failed write
// (recgap2, 2026-12-06). This test runs on every OS: the cases that hold on
// all of them are listed here, and each OS adds the errors that are its own
// spelling of a closed pipe (brokenPipeHere) and the ones that are somebody
// else's (notBrokenPipeHere) in pipe_here_*_test.go.
func TestIsBrokenPipe(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"EPIPE", syscall.EPIPE, true},
		{"EPIPE in a PathError", &os.PathError{Op: "write", Path: "|1", Err: syscall.EPIPE}, true},
		{"EPIPE in an OpError", &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.EPIPE)}, true},
		{"EPIPE wrapped with %w", fmt.Errorf("writing the card: %w", syscall.EPIPE), true},
		{"disk full", syscall.ENOSPC, false},
		{"EOF", io.EOF, false},
		{"short write", io.ErrShortWrite, false},
		{"closed file", os.ErrClosed, false},
	} {
		if got := IsBrokenPipe(tc.err); got != tc.want {
			t.Errorf("%s: IsBrokenPipe(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
	for _, err := range brokenPipeHere {
		if !IsBrokenPipe(err) {
			t.Errorf("IsBrokenPipe(%v) = false, want true on this OS", err)
		}
		if !IsBrokenPipe(&os.PathError{Op: "write", Path: "|1", Err: err}) {
			t.Errorf("IsBrokenPipe(PathError{%v}) = false, want true on this OS", err)
		}
		if !IsBrokenPipe(fmt.Errorf("writing the card: %w", err)) {
			t.Errorf("IsBrokenPipe(wrapped %v) = false, want true on this OS", err)
		}
	}
	for _, err := range notBrokenPipeHere {
		if IsBrokenPipe(err) {
			t.Errorf("IsBrokenPipe(%v) = true, want false on this OS (another system's pipe error)", err)
		}
	}
}
