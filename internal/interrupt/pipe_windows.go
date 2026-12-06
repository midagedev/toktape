//go:build windows

package interrupt

import (
	"errors"
	"syscall"
)

// The three errors a Windows write returns for a pipe whose other end is closed
// (winerror.h): ERROR_BROKEN_PIPE, "the pipe has been ended", ERROR_NO_DATA,
// "the pipe is being closed", and ERROR_PIPE_NOT_CONNECTED, "there is no
// process on the other end of the pipe" (recgap3, 2026-12-06: the third is what
// a write returns once the reader has gone and the pipe has been disconnected
// rather than closed). Go keeps them as they are, so none of them matches
// syscall.EPIPE.
const (
	errorBrokenPipe       syscall.Errno = 109
	errorNoData           syscall.Errno = 232
	errorPipeNotConnected syscall.Errno = 233
)

func osBrokenPipe(err error) bool {
	return errors.Is(err, errorBrokenPipe) || errors.Is(err, errorNoData) || errors.Is(err, errorPipeNotConnected)
}
