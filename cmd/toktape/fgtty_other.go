//go:build !unix && !windows

package main

import "os"

// foregroundTTY is no terminal where there is no process-group model: nothing
// here can be asked through a terminal that is known to answer (recgap6,
// 2026-12-06). Its callers take their no-terminal branch, as on Windows.
func foregroundTTY() (*os.File, bool) { return nil, false }

// controllingTerminal is true where there is no console to probe: bubbletea
// opens the terminal itself there, and a failure to is left to it.
func controllingTerminal() bool { return true }
