//go:build windows

package interrupt

// On Windows a write returns ERROR_BROKEN_PIPE, ERROR_NO_DATA or
// ERROR_PIPE_NOT_CONNECTED for a pipe whose reader closed, and none is EPIPE.
var (
	brokenPipeHere    = []error{errorBrokenPipe, errorNoData, errorPipeNotConnected}
	notBrokenPipeHere []error
)
