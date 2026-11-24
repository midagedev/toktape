package eval

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"time"
)

// containerSandbox runs each program in a fresh container.
type containerSandbox struct {
	bin   string // the absolute path of docker or podman
	image string
	seq   atomic.Int64
}

func (c *containerSandbox) Kind() string { return SandboxContainer }

// containerArgs is the command line of one program's container. The root is
// read-only with a small tmpfs for /tmp, there is no network and no
// capability, the user is nobody, memory, processes and file size are capped,
// and the program arrives on stdin so nothing of the host is mounted.
func containerArgs(name, image string) []string {
	return []string{
		"run", "--rm", "-i", "--name", name, "--pull", "never",
		"--network", "none",
		"--memory", strconv.Itoa(sandboxMemoryBytes), "--memory-swap", strconv.Itoa(sandboxMemoryBytes),
		"--pids-limit", strconv.Itoa(sandboxProcesses),
		"--read-only", "--tmpfs", "/tmp:rw,size=256m",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--ulimit", fmt.Sprintf("fsize=%d", sandboxFileBytes), "--ulimit", "core=0",
		"--user", "65534:65534",
		"-e", "HOME=/tmp", "-e", "LANG=C.UTF-8", "-e", "PYTHONDONTWRITEBYTECODE=1",
		"-e", "OPENBLAS_NUM_THREADS=1", "-e", "OMP_NUM_THREADS=1", "-e", "MKL_NUM_THREADS=1",
		"-w", "/tmp",
		image, "python3", "-B", "-",
	}
}

func (c *containerSandbox) Run(ctx context.Context, program string, timeout time.Duration) (RunResult, error) {
	name := fmt.Sprintf("toktape-eval-%d-%d", os.Getpid(), c.seq.Add(1))
	cmd := exec.Command(c.bin, containerArgs(name, c.image)...)
	cmd.Env = os.Environ()
	res, err := runBounded(ctx, cmd, program, timeout, func() {
		// Killing the client does not stop the container: remove it by name.
		rm, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = exec.CommandContext(rm, c.bin, "rm", "-f", name).Run()
	})
	if err != nil {
		return res, err
	}
	// The container tool's own failures (no such image, a daemon that went
	// away) end 125 to 127; a program's never do on a clean interpreter.
	if !res.TimedOut && res.ExitCode >= 125 && res.ExitCode <= 127 {
		return res, fmt.Errorf("%s run ended %d: %s", c.bin, res.ExitCode, firstLine(res.Stderr))
	}
	return res, nil
}

func firstLine(s string) string {
	for i := range s {
		if s[i] == '\n' {
			return s[:i]
		}
	}
	return s
}

// openContainer finds docker or podman, checks that its daemon answers and
// that the image is there (a run never pulls: an image fetched in the middle
// of a timed run is a network use nobody asked for).
func openContainer(ctx context.Context, cfg SandboxConfig, m machine) (Sandbox, error) {
	var bin, last string
	for _, name := range []string{"docker", "podman"} {
		path, err := m.lookPath(name)
		if err != nil {
			continue
		}
		if err := m.probe(ctx, path, "info"); err != nil {
			last = fmt.Sprintf("%s is installed but does not answer (%v)", name, err)
			continue
		}
		bin = path
		break
	}
	if bin == "" {
		if last != "" {
			return nil, fmt.Errorf("%s", last)
		}
		return nil, fmt.Errorf("no docker or podman on the PATH")
	}
	if err := m.probe(ctx, bin, "image", "inspect", cfg.Image); err != nil {
		return nil, fmt.Errorf("the container image %q is not here (%v): build it with printf 'FROM python:3.12-slim\\nRUN pip install numpy\\n' | docker build -t %s -, or name one with --sandbox-image", cfg.Image, err, DefaultSandboxImage)
	}
	return &containerSandbox{bin: bin, image: cfg.Image}, nil
}
