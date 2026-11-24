//go:build !unix

package main

import (
	"fmt"

	"github.com/midagedev/toktape/internal/eval"
)

func newSeatbelt(string) (eval.Sandbox, error) {
	return nil, fmt.Errorf("--code needs macOS's sandbox-exec")
}
