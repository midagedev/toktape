//go:build !windows

package interrupt

import "syscall"

// Outside Windows a closed pipe is EPIPE and nothing else. The Windows three
// (ERROR_BROKEN_PIPE 109, ERROR_NO_DATA 232, ERROR_PIPE_NOT_CONNECTED 233) must
// not read as one here: 109 is ETOOMANYREFS on Linux, and a write that fails
// for that reason is not a reader that went away.
var (
	brokenPipeHere    []error
	notBrokenPipeHere = []error{syscall.Errno(109), syscall.Errno(232), syscall.Errno(233)}
)
