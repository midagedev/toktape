package interrupt

import "syscall"

// The browser player links this package through the card, which reads
// IsReason. Go's js port has no SIGHUP and no SIGPIPE, and a page receives no
// signals, so these two only have to be values no real signal there has: they
// are past every number os/signal accepts, so it ignores them.
const (
	sigHUP  = syscall.Signal(1001)
	sigPIPE = syscall.Signal(1013)
)
