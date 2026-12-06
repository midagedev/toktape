//go:build !unix && !windows

package main

import "os"

// foregroundGroup is false where there is no process-group model: nothing
// here can be asked through a terminal that is known to answer.
func foregroundGroup(*os.File) bool { return false }

// controllingTerminal is true where there is no console to probe: bubbletea
// opens the terminal itself there, and a failure to is left to it.
func controllingTerminal() bool { return true }
