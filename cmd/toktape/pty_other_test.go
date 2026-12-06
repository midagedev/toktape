//go:build !windows && !linux && !darwin

package main

import (
	"errors"
	"os"
)

// unlockPTY is not written for this platform: openPTY skips the test.
func unlockPTY(*os.File) (string, error) { return "", errors.New("no pty helper for this platform") }
