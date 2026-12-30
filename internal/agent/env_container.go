package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
)

// containerEnv runs each script in a fresh container with the workspace bound
// at /work. The root is read-only with a small tmpfs for /tmp, there is no
// network and no capability, memory, processes and file size are capped. The
// user is the invoking user (so files the script makes can be removed by the
// host) or nobody when toktape runs as root, whose workspaces are chowned.
type containerEnv struct {
	bin    string
	image  string
	user   string
	nobody bool
	seq    atomic.Int64
}

func (c *containerEnv) Kind() string { return EnvContainer }

// containerArgs is the command line of one script's container.
func containerArgs(name, image, user string, s RunSpec) []string {
	work := s.Work + ":/work"
	if s.WorkRO {
		work += ":ro"
	}
	args := []string{
		"run", "--rm", "--name", name, "--pull", "never",
		"--network", "none",
		"--memory", strconv.Itoa(sandboxMemoryBytes), "--memory-swap", strconv.Itoa(sandboxMemoryBytes),
		"--pids-limit", strconv.Itoa(sandboxProcesses),
		"--read-only", "--tmpfs", "/tmp:rw,size=256m",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--ulimit", fmt.Sprintf("fsize=%d", sandboxFileBytes), "--ulimit", "core=0",
		"--user", user,
		"-e", "HOME=/tmp", "-e", "LANG=C.UTF-8", "-e", "PYTHONDONTWRITEBYTECODE=1",
		"-e", "WORK_DIR=/work", "-e", "CHECK_DIR=/check",
	}
	for _, e := range s.Env {
		args = append(args, "-e", e)
	}
	args = append(args, "-v", work)
	if s.Check != "" {
		args = append(args, "-v", s.Check+":/check:ro")
	}
	return append(args, "-w", "/work", image, "sh", "-c", s.Script)
}

func (c *containerEnv) Run(ctx context.Context, s RunSpec) (Result, error) {
	if c.nobody {
		if err := chownTree(s.Work, 65534); err != nil {
			return Result{}, err
		}
	}
	name := fmt.Sprintf("toktape-agent-%d-%d", os.Getpid(), c.seq.Add(1))
	cmd := exec.Command(c.bin, containerArgs(name, c.image, c.user, s)...)
	cmd.Env = os.Environ()
	res, err := runBounded(ctx, cmd, s.Timeout, func() {
		// Killing the client does not stop the container: remove it by name.
		removeContainer(c.bin, name)
	})
	if err != nil {
		return res, err
	}
	// 125 is the container tool's own failure (no such image, a daemon that
	// went away). 126 and 127 are the script's: `sh -c typo` ends 127, and a
	// model's typo is its own result, not a sandbox fault.
	if !res.TimedOut && res.ExitCode == 125 {
		return res, fmt.Errorf("%s run ended 125: %s", c.bin, firstLine(res.Output))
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
// of an episode is a network use nobody asked for).
func openContainer(ctx context.Context, cfg EnvConfig, m machine) (Env, error) {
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
		return nil, fmt.Errorf("the container image %q is not here (%v): `docker pull %s`, or name another with --sandbox-image (agentsmoke: --image)", cfg.Image, err, DefaultImage)
	}
	c := &containerEnv{bin: bin, image: cfg.Image}
	if m.euid == 0 {
		c.user, c.nobody = "65534:65534", true
	} else {
		c.user = fmt.Sprintf("%d:%d", m.euid, m.egid)
	}
	return c, nil
}
