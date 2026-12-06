//go:build windows

package interrupt

import (
	"errors"
	"syscall"
)

// The two errors WriteFile returns for a pipe whose other end is closed
// (winerror.h): ERROR_BROKEN_PIPE, "the pipe has been ended", and
// ERROR_NO_DATA, "the pipe is being closed". Go keeps them as they are, so
// they never match syscall.EPIPE.
const (
	errorBrokenPipe syscall.Errno = 109
	errorNoData     syscall.Errno = 232
)

func osBrokenPipe(err error) bool {
	return errors.Is(err, errorBrokenPipe) || errors.Is(err, errorNoData)
}
