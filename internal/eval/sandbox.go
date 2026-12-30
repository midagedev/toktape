package eval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Where model-written code runs. A HumanEval reply is a program a model wrote,
// and it is run with the task's tests: never in toktape's process, and never
// as the invoking user with a network. Two sandboxes, picked in this order:
//
//   - container: docker or podman, --network none, a read-only root, a memory
//     cap, a process cap, no capabilities, an unprivileged user. The program
//     goes in on stdin, so no host path is mounted.
//   - nobody-nonet: Linux only, no container tool. A new network namespace
//     (`unshare -n`) and, since an unprivileged user cannot become another
//     user, the program runs as `nobody` when toktape runs as root (setpriv).
//   - userns-nonet: Linux only, toktape runs as an ordinary user. A new user
//     and network namespace (`unshare -rn`): no network, but the program is
//     still the invoking user for the files it can reach; the prelude keeps it
//     from deleting them and a cap on file size and address space bounds it.
//
// macOS has no network namespace: the code suite is refused by name unless a
// container tool answers. The sandbox that ran is recorded on the tape
// (EvalSummary.Sandbox).

// Sandbox kinds, as EvalSummary.Sandbox records them.
const (
	SandboxContainer   = "container"
	SandboxNobodyNoNet = "nobody-nonet"
	SandboxUserNSNoNet = "userns-nonet"
)

// The caps every sandboxed program runs under.
const (
	sandboxOutputTail   = 64 << 10
	sandboxMemoryBytes  = 4 << 30  // container memory
	sandboxFileBytes    = 64 << 20 // largest file a program may write
	sandboxAddressBytes = 8 << 30  // address space of a namespace sandbox
	sandboxProcesses    = 512      // container process count
)

// SandboxModes are the values of --sandbox.
var SandboxModes = []string{"auto", "container", "userns"}

// ErrNoSandbox marks a machine on which model-written code cannot be run
// safely: the code suite is refused instead of run unsandboxed.
var ErrNoSandbox = errors.New("no sandbox for model-written code")

// RunResult is one finished program.
type RunResult struct {
	// ExitCode is the process's code, or minus the signal that killed it.
	ExitCode int
	// Stdout and Stderr are the last 64 KiB of each.
	Stdout, Stderr string
	TimedOut       bool
}

// Sandbox runs one Python program, given on stdin, and reports how it ended.
// A program that fails is a RunResult; the error is for a sandbox that could
// not run it at all.
type Sandbox interface {
	Kind() string
	Run(ctx context.Context, program string, timeout time.Duration) (RunResult, error)
}

// serialSandbox runs one program at a time, however many items are in flight.
// Two programs would not collide in a sandbox's own names (each run has its own
// container or temp directory and its own process group), but they would share
// the machine: a test's wall limit would then depend on how many others run
// beside it, and in a namespace sandbox the programs also share a user, who can
// signal every one of them. So a verdict never depends on --parallel.
type serialSandbox struct {
	Sandbox
	turn chan struct{}
}

func oneProgramAtATime(sb Sandbox) Sandbox {
	return &serialSandbox{Sandbox: sb, turn: make(chan struct{}, 1)}
}

func (s *serialSandbox) Run(ctx context.Context, program string, timeout time.Duration) (RunResult, error) {
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		return RunResult{}, ctx.Err()
	}
	return s.Sandbox.Run(ctx, program, timeout)
}

// SandboxConfig is what --sandbox, --sandbox-image and --python say.
type SandboxConfig struct {
	Mode   string // "auto" (default), "container" or "userns"
	Image  string // the container's image, which needs python3 and numpy
	Python string // the interpreter for the namespace sandboxes ("python3")
}

// DefaultSandboxImage is the container image the code suite uses unless
// --sandbox-image names another. No registry image carries numpy, which the
// plus tests import, so the hint on a refusal says how to build this one.
const DefaultSandboxImage = "toktape-eval"

// SandboxDockerfile is what builds DefaultSandboxImage.
const SandboxDockerfile = "FROM python:3.12-slim\nRUN pip install --no-cache-dir numpy\n"

// machine is what OpenSandbox asks the host: a seam, so the refusals are
// tested on a machine that is not the one the test runs on.
type machine struct {
	goos     string
	euid     int
	lookPath func(string) (string, error)
	// probe runs a command to completion and reports whether it succeeded.
	probe func(ctx context.Context, name string, args ...string) error
}

func hostMachine() machine {
	return machine{
		goos:     runtime.GOOS,
		euid:     os.Geteuid(),
		lookPath: exec.LookPath,
		probe: func(ctx context.Context, name string, args ...string) error {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, name, args...).Run()
		},
	}
}

// OpenSandbox picks the sandbox for this machine and checks that it works,
// that the interpreter in it can import numpy, and returns it. When none
// fits it returns an ErrNoSandbox error that says what to install or pass.
func OpenSandbox(ctx context.Context, cfg SandboxConfig) (Sandbox, error) {
	return openSandbox(ctx, cfg, hostMachine())
}

func openSandbox(ctx context.Context, cfg SandboxConfig, m machine) (Sandbox, error) {
	if cfg.Mode == "" {
		cfg.Mode = "auto"
	}
	if cfg.Python == "" {
		cfg.Python = "python3"
	}
	if cfg.Image == "" {
		cfg.Image = DefaultSandboxImage
	}
	switch cfg.Mode {
	case "auto", "container", "userns":
	default:
		return nil, fmt.Errorf("--sandbox %q: use auto, container or userns", cfg.Mode)
	}
	var why []string
	if cfg.Mode != "userns" {
		sb, err := openContainer(ctx, cfg, m)
		if err == nil {
			return checkNumpy(ctx, sb)
		}
		if cfg.Mode == "container" {
			return nil, fmt.Errorf("%w: --sandbox container: %v", ErrNoSandbox, err)
		}
		why = append(why, err.Error())
	}
	if m.goos != "linux" {
		if cfg.Mode == "userns" {
			return nil, fmt.Errorf("%w: --sandbox userns needs Linux, this is %s", ErrNoSandbox, m.goos)
		}
		return nil, fmt.Errorf("%w: %s has no network namespace, so the code suite needs a container tool (docker or podman) answering: %s",
			ErrNoSandbox, m.goos, strings.Join(why, "; "))
	}
	sb, err := openNamespace(ctx, cfg, m)
	if err != nil {
		return nil, fmt.Errorf("%w: %s; %s", ErrNoSandbox, strings.Join(append(why, "no namespace sandbox"), "; "), err)
	}
	return checkNumpy(ctx, sb)
}

// checkNumpy holds the sandbox to the one thing the plus tests need from the
// interpreter: 163 of the 164 tasks import numpy, and a sandbox without it
// would score the model for the sandbox's missing package.
func checkNumpy(ctx context.Context, sb Sandbox) (Sandbox, error) {
	res, err := sb.Run(ctx, "import numpy, numpy.testing\n", 60*time.Second)
	if err != nil {
		return nil, fmt.Errorf("%w: the %s sandbox could not run a program: %v", ErrNoSandbox, sb.Kind(), err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		last := strings.TrimSpace(res.Stderr)
		if i := strings.LastIndex(last, "\n"); i >= 0 {
			last = last[i+1:]
		}
		return nil, fmt.Errorf("%w: the %s sandbox's python cannot import numpy (%s), and the plus tests of 163 of 164 tasks import it: %s",
			ErrNoSandbox, sb.Kind(), clipText(last, 120), numpyHint(sb))
	}
	return sb, nil
}

func numpyHint(sb Sandbox) string {
	if sb.Kind() == SandboxContainer {
		return fmt.Sprintf("build an image that has it (printf 'FROM python:3.12-slim\\nRUN pip install numpy\\n' | docker build -t %s -) or name one with --sandbox-image", DefaultSandboxImage)
	}
	return "install numpy for the interpreter in the system site (an unprivileged user's own site is also read) or name another with --python"
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// tailBuffer keeps the last n bytes written to it.
type tailBuffer struct {
	n   int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.n {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.n:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	b := t.buf
	if len(b) > t.n {
		b = b[len(b)-t.n:]
	}
	return string(bytes.ToValidUTF8(b, []byte("�")))
}

// runBounded runs cmd with the program on stdin until it exits, the timeout
// passes or ctx ends. On a timeout it calls onTimeout (which stops whatever the
// kill of cmd cannot reach, a container) and kills the process group.
func runBounded(ctx context.Context, cmd *exec.Cmd, program string, timeout time.Duration, onTimeout func()) (RunResult, error) {
	out, errOut := &tailBuffer{n: sandboxOutputTail}, &tailBuffer{n: sandboxOutputTail}
	cmd.Stdin = strings.NewReader(program)
	cmd.Stdout, cmd.Stderr = out, errOut
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return RunResult{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return RunResult{}, err
		}
		return RunResult{ExitCode: exitCodeOf(cmd.ProcessState), Stdout: out.String(), Stderr: errOut.String()}, nil
	case <-timer.C:
		if onTimeout != nil {
			onTimeout()
		}
		killProcessGroup(cmd)
		<-done
		return RunResult{TimedOut: true, ExitCode: -1, Stdout: out.String(), Stderr: errOut.String()}, nil
	case <-ctx.Done():
		if onTimeout != nil {
			onTimeout()
		}
		killProcessGroup(cmd)
		<-done
		return RunResult{}, ctx.Err()
	}
}
