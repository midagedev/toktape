//go:build !js

package interrupt

import "syscall"

const (
	sigHUP  = syscall.SIGHUP
	sigPIPE = syscall.SIGPIPE
)
