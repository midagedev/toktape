//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/midagedev/toktape/internal/eval"
)

// seatbelt runs a program under macOS's sandbox-exec with the network denied
// and file writes allowed only in the program's own temp directory.
type seatbelt struct{ python, userBase string }

func newSeatbelt(python string) (eval.Sandbox, error) {
	if runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("--code here uses macOS's sandbox-exec; on Linux run toktape eval's own sandbox")
	}
	path, err := exec.LookPath(python)
	if err != nil {
		return nil, err
	}
	out, err := exec.Command(path, "-c", "import site; print(site.getuserbase())").Output()
	if err != nil {
		return nil, err
	}
	return &seatbelt{python: path, userBase: strings.TrimSpace(string(out))}, nil
}

func (s *seatbelt) Kind() string { return "seatbelt" }

func (s *seatbelt) Run(ctx context.Context, program string, timeout time.Duration) (eval.RunResult, error) {
	dir, err := os.MkdirTemp("", "pyrescore-")
	if err != nil {
		return eval.RunResult{}, err
	}
	defer os.RemoveAll(dir)
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return eval.RunResult{}, err
	}
	profile := fmt.Sprintf(`(version 1)
(allow default)
(deny network*)
(deny file-write*)
(allow file-write* (subpath %q) (literal "/dev/null") (literal "/dev/dtracehelper"))
`, real)
	cmd := exec.Command("sandbox-exec", "-p", profile, s.python, "-B", "-")
	cmd.Dir = real
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + real, "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1",
		"OPENBLAS_NUM_THREADS=1", "OMP_NUM_THREADS=1", "MKL_NUM_THREADS=1", "PYTHONUSERBASE=" + s.userBase}
	cmd.Stdin = strings.NewReader(program)
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return eval.RunResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		code := cmd.ProcessState.ExitCode()
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = -int(ws.Signal())
		}
		return eval.RunResult{ExitCode: code, Stdout: tail(out.String()), Stderr: tail(errOut.String())}, nil
	case <-time.After(timeout):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return eval.RunResult{TimedOut: true, ExitCode: -1, Stdout: tail(out.String()), Stderr: tail(errOut.String())}, nil
	case <-ctx.Done():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return eval.RunResult{}, ctx.Err()
	}
}

func tail(s string) string {
	if len(s) > 64<<10 {
		return s[len(s)-64<<10:]
	}
	return s
}
