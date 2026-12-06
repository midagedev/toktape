//go:build !windows

package interrupt

// osBrokenPipe is the system's own spelling of a broken pipe besides EPIPE:
// none outside Windows, where a write to a closed pipe is EPIPE.
func osBrokenPipe(error) bool { return false }
