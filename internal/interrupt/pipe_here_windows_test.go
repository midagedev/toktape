//go:build windows

package interrupt

// On Windows WriteFile returns ERROR_BROKEN_PIPE or ERROR_NO_DATA for a pipe
// whose reader closed, and neither is EPIPE.
var (
	brokenPipeHere    = []error{errorBrokenPipe, errorNoData}
	notBrokenPipeHere []error
)
