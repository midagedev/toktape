package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// An Env runs one shell script against an episode's workspace and says how it
// ended. The shell tool is one Run, and so is the checker after the episode:
// the workspace is bound read-write for the first and read-only for the
// second, and the checker's own directory (never the workspace) is bound
// read-only beside it. Nothing a Run starts outlives it.
//
// The script finds its two directories in $WORK_DIR and $CHECK_DIR, which are
// /work and /check in a container and the host paths elsewhere; its working
// directory is the workspace.
type Env interface {
	// Kind names the sandbox as the report records it.
	Kind() string
	Run(ctx context.Context, s RunSpec) (Result, error)
}

// RunSpec is one script run.
type RunSpec struct {
	Work    string // host path of the workspace
	Check   string // host path of the checker's directory; "" binds none
	Script  string // run as `sh -c`
	Timeout time.Duration
	// WorkRO binds the workspace read-only (the checker's run).
	WorkRO bool
	// Env adds variables to the script's environment.
	Env []string
}

// Result is one finished script. A script that fails is a Result; the error
// of Run is for a sandbox that could not run it at all.
type Result struct {
	// ExitCode is the shell's, or minus the signal that killed it.
	ExitCode int
	// Output is the last sandboxOutputTail bytes of stdout and stderr
	// together, in the order they were written.
	Output   string
	TimedOut bool
}

// The caps every sandboxed script runs under.
const (
	sandboxOutputTail   = 64 << 10
	sandboxMemoryBytes  = 2 << 30
	sandboxFileBytes    = 64 << 20
	sandboxAddressBytes = 8 << 30
	sandboxProcesses    = 256
)

// Sandbox kinds, as AgentSuiteSummary-side reports record them.
const (
	EnvContainer   = "container"
	EnvNobodyNoNet = "nobody-nonet"
	EnvUserNSNoNet = "userns-nonet"
	// EnvUnsandboxed runs scripts as the invoking user with a network. It is
	// for tests that run only code this repository wrote (the reference
	// solutions and the checkers); OpenEnv never returns it.
	EnvUnsandboxed = "unsandboxed-host"
)

// ErrNoSandbox marks a machine on which model-written code cannot be run
// safely: the suite is refused instead of run unsandboxed.
var ErrNoSandbox = errors.New("no sandbox for model-written code")

// UnsandboxedEnv runs a script as the invoking user on the host, with a
// network. Only for trusted code (the task self-test); a model's tool calls
// never go through it outside a test.
func UnsandboxedEnv() Env { return hostEnv{} }

type hostEnv struct{}

func (hostEnv) Kind() string { return EnvUnsandboxed }

func (hostEnv) Run(ctx context.Context, s RunSpec) (Result, error) {
	tmp, err := os.MkdirTemp("", "toktape-agent-host-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(tmp)
	cmd := exec.Command("sh", "-c", s.Script)
	cmd.Dir = s.Work
	cmd.Env = scriptEnv(s, s.Work, s.Check, tmp)
	return runBounded(ctx, cmd, s.Timeout, nil)
}

// scriptEnv is the environment of a script that runs on the host's paths. home
// is the run's own directory, removed after it: temporary files go there too, so
// a checker leaves none on the machine.
func scriptEnv(s RunSpec, work, check, home string) []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home, "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1",
		"WORK_DIR=" + work, "CHECK_DIR=" + check,
	}
	return append(env, s.Env...)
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

// runBounded runs cmd until it exits, the timeout passes or ctx ends. On a
// timeout it calls onStop (which stops what the kill of cmd cannot reach, a
// container) and kills the process group. A ctx that ended is an error, not a
// timeout, so the caller can tell its own wall cap from the script's.
func runBounded(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, onStop func()) (Result, error) {
	out := &tailBuffer{n: sandboxOutputTail}
	cmd.Stdin = nil
	cmd.Stdout, cmd.Stderr = out, out // one writer: one copying goroutine, so the order holds
	setProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	stop := func() {
		if onStop != nil {
			onStop()
		}
		killProcessGroup(cmd)
		<-done
	}
	select {
	case err := <-done:
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return Result{}, err
		}
		return Result{ExitCode: exitCodeOf(cmd.ProcessState), Output: out.String()}, nil
	case <-timer.C:
		stop()
		return Result{TimedOut: true, ExitCode: -1, Output: out.String()}, nil
	case <-ctx.Done():
		stop()
		return Result{Output: out.String()}, ctx.Err()
	}
}

// DefaultImage is the container image the suite runs in unless --sandbox-image names
// another: Python 3 and coreutils, which is all a task may use. A run never
// pulls, so the hint on a refusal says how to get it.
const DefaultImage = "python:3.12-slim"

// EnvConfig is what --sandbox, --sandbox-image, --python and the smoke
// binary's --work-root say.
type EnvConfig struct {
	Mode  string // "auto" (default), "container" or "userns"
	Image string
	// Python is the interpreter the namespace sandboxes run as python3, a name
	// on the PATH or a path; "" and "python3" are the PATH's own. A container
	// has its image's.
	Python string
	// WorkRoot holds the episodes' directories. It must be under the home
	// directory: a container tool in a VM (colima, docker desktop) shares only
	// that. "" means <user cache dir>/toktape/agent.
	WorkRoot string
}

// EnvModes are the values of --sandbox.
var EnvModes = []string{"auto", "container", "userns"}

// machine is what OpenEnv asks the host: a seam, so the refusals are tested on
// a machine that is not the one the test runs on.
type machine struct {
	goos     string
	euid     int
	egid     int
	lookPath func(string) (string, error)
	// probe runs a command to completion and reports whether it succeeded.
	probe func(ctx context.Context, name string, args ...string) error
}

func hostMachine() machine {
	return machine{
		goos: goos(), euid: os.Geteuid(), egid: os.Getegid(),
		lookPath: exec.LookPath,
		probe: func(ctx context.Context, name string, args ...string) error {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, name, args...).Run()
		},
	}
}

// OpenEnv picks the episode sandbox for this machine, checks that a workspace
// bound into it is seen by the script and written back, and returns it with
// the directory the episodes live under. When none fits it returns an
// ErrNoSandbox error that says what to install or pass.
func OpenEnv(ctx context.Context, cfg EnvConfig) (Env, string, error) {
	return openEnv(ctx, cfg, hostMachine())
}

func openEnv(ctx context.Context, cfg EnvConfig, m machine) (Env, string, error) {
	if cfg.Mode == "" {
		cfg.Mode = "auto"
	}
	if cfg.Image == "" {
		cfg.Image = DefaultImage
	}
	root, err := workRoot(cfg.WorkRoot)
	if err != nil {
		return nil, "", err
	}
	switch cfg.Mode {
	case "auto", "container", "userns":
	default:
		return nil, "", fmt.Errorf("--sandbox %q: use auto, container or userns", cfg.Mode)
	}
	var why []string
	if cfg.Mode != "userns" {
		env, err := openContainer(ctx, cfg, m)
		if err == nil {
			return checked(ctx, env, root)
		}
		if cfg.Mode == "container" {
			return nil, "", fmt.Errorf("%w: --sandbox container: %v", ErrNoSandbox, err)
		}
		why = append(why, err.Error())
	}
	if m.goos != "linux" {
		if cfg.Mode == "userns" {
			return nil, "", fmt.Errorf("%w: --sandbox userns needs Linux, this is %s", ErrNoSandbox, m.goos)
		}
		return nil, "", fmt.Errorf("%w: %s has no network namespace, so the agent suite needs a container tool (docker or podman) answering: %s",
			ErrNoSandbox, m.goos, strings.Join(why, "; "))
	}
	env, err := openNamespace(ctx, m, cfg.Python, root)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %s; %s", ErrNoSandbox, strings.Join(append(why, "no namespace sandbox"), "; "), err)
	}
	return checked(ctx, env, root)
}

// checked is the open-time probe: a sentinel the host writes must be read by a
// script in the sandbox, and one the script writes must be read by the host.
// A container tool in a VM that shares only the home directory otherwise
// mounts a temp directory empty, and every task would fail for it.
func checked(ctx context.Context, env Env, root string) (Env, string, error) {
	if k := env.Kind(); k == EnvNobodyNoNet || (k == EnvContainer && env.(*containerEnv).nobody) {
		if err := reachableByOthers(root); err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrNoSandbox, err)
		}
	}
	// The probe uses the episode layout, so a directory the sandbox's user
	// cannot pass through fails here and not in every task.
	ep, err := newEpisodeDirs(root)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrNoSandbox, err)
	}
	defer ep.remove()
	dir := ep.work
	const sentinel = "toktape-agent-probe"
	if err := os.WriteFile(dir+"/in", []byte(sentinel), 0o644); err != nil {
		return nil, "", err
	}
	res, err := env.Run(ctx, RunSpec{
		Work: dir, Timeout: 60 * time.Second,
		Script: `test "$(cat in)" = ` + sentinel + ` && printf back > out && python3 -c 'import sys; sys.exit(0)'`,
	})
	if err != nil {
		return nil, "", fmt.Errorf("%w: the %s sandbox could not run a script: %v", ErrNoSandbox, env.Kind(), err)
	}
	if res.TimedOut || res.ExitCode != 0 {
		return nil, "", fmt.Errorf("%w: the %s sandbox does not see the workspace or has no python3 (exit %d: %s); the workspace root %s must be shared with it",
			ErrNoSandbox, env.Kind(), res.ExitCode, strings.TrimSpace(clip(res.Output, 200)), root)
	}
	if b, err := os.ReadFile(dir + "/out"); err != nil || string(b) != "back" {
		return nil, "", fmt.Errorf("%w: the %s sandbox ran, but what it wrote into the workspace did not reach %s", ErrNoSandbox, env.Kind(), root)
	}
	return env, root, nil
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// workRoot is the directory the episodes live under, created if absent.
func workRoot(given string) (string, error) {
	switch {
	case given != "":
	case os.Geteuid() == 0:
		// A private home (0700) cannot be walked by the user a root toktape
		// drops the scripts to; the temp area can.
		given = "/var/tmp/toktape-agent"
	default:
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("no cache directory for the episode workspaces: %w (set HOME, or pass agentsmoke's --work-root)", err)
		}
		given = cache + "/toktape/agent"
	}
	if err := os.MkdirAll(given, 0o755); err != nil {
		return "", err
	}
	return given, nil
}

// reachableByOthers checks that every directory from the root of the
// filesystem down to dir can be searched by a user that is not its owner: the
// scripts of a root toktape run as nobody and open files by absolute path.
func reachableByOthers(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for p := abs; ; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		if fi.Mode().Perm()&0o001 == 0 {
			return fmt.Errorf("%s (%v) cannot be searched by the user the scripts run as; pass --work-root under a world-searchable directory such as /var/tmp", p, fi.Mode().Perm())
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}
