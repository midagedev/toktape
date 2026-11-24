package eval

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"
)

// namespaceSandbox runs each program under `unshare -n`: a network namespace
// with no interface, not even a working loopback. As root the program is
// dropped to nobody with setpriv; as anyone else `unshare -rn` also makes a
// user namespace, in which the invoking user is root and no more than itself
// outside it. prlimit caps the file size, the core size and the address space.
type namespaceSandbox struct {
	kind                     string
	unshare, prlimit, python string
	setpriv                  string // "" unless running as root
	userBase                 string
}

func (n *namespaceSandbox) Kind() string { return n.kind }

// namespaceArgs is the command line of one program: prlimit, unshare, and
// under root setpriv, then the interpreter reading the program from stdin.
func namespaceArgs(n *namespaceSandbox) []string {
	args := []string{
		n.prlimit,
		"--fsize=" + strconv.Itoa(sandboxFileBytes),
		"--core=0",
		"--as=" + strconv.Itoa(sandboxAddressBytes),
		n.unshare,
	}
	if n.setpriv != "" {
		args = append(args, "-n", n.setpriv, "--reuid=65534", "--regid=65534", "--clear-groups", "--no-new-privs")
	} else {
		args = append(args, "-rn")
	}
	return append(args, n.python, "-B", "-")
}

func (n *namespaceSandbox) Run(ctx context.Context, program string, timeout time.Duration) (RunResult, error) {
	dir, err := os.MkdirTemp("", "toktape-eval-")
	if err != nil {
		return RunResult{}, err
	}
	defer os.RemoveAll(dir)
	if n.setpriv != "" {
		// The program runs as nobody: its working directory has to be nobody's.
		if err := os.Chown(dir, 65534, 65534); err != nil {
			return RunResult{}, fmt.Errorf("giving the program a directory of its own: %w", err)
		}
	}
	args := namespaceArgs(n)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1",
		"OPENBLAS_NUM_THREADS=1", "OMP_NUM_THREADS=1", "MKL_NUM_THREADS=1",
	}
	if n.userBase != "" {
		// HOME is the temp directory, which would hide a numpy installed in the
		// real home's user site; the real root is passed explicitly.
		cmd.Env = append(cmd.Env, "PYTHONUSERBASE="+n.userBase)
	}
	return runBounded(ctx, cmd, program, timeout, nil)
}

// openNamespace is the Linux sandbox without a container tool.
func openNamespace(ctx context.Context, cfg SandboxConfig, m machine) (Sandbox, error) {
	n := &namespaceSandbox{}
	for _, need := range []struct {
		name string
		into *string
	}{{"unshare", &n.unshare}, {"prlimit", &n.prlimit}} {
		path, err := m.lookPath(need.name)
		if err != nil {
			return nil, fmt.Errorf("no %s on the PATH (util-linux)", need.name)
		}
		*need.into = path
	}
	python, err := m.lookPath(cfg.Python)
	if err != nil {
		return nil, fmt.Errorf("no %s on the PATH (--python names the interpreter)", cfg.Python)
	}
	n.python = python
	if m.euid == 0 {
		path, err := m.lookPath("setpriv")
		if err != nil {
			return nil, fmt.Errorf("toktape runs as root and there is no setpriv (util-linux) to drop the program to nobody; run toktape as an ordinary user or install it")
		}
		n.setpriv, n.kind = path, SandboxNobodyNoNet
		if err := m.probe(ctx, n.unshare, "-n", path, "--reuid=65534", "--regid=65534", "--clear-groups", "true"); err != nil {
			return nil, fmt.Errorf("`unshare -n` and setpriv do not work here (%v)", err)
		}
	} else {
		n.kind = SandboxUserNSNoNet
		if err := m.probe(ctx, n.unshare, "-rn", "true"); err != nil {
			return nil, fmt.Errorf("`unshare -rn` does not work here (%v): unprivileged user namespaces are off", err)
		}
		n.userBase = userSiteBase(ctx, m, python)
	}
	return n, nil
}

// userSiteBase is the interpreter's user-site root ("" when it cannot say).
func userSiteBase(ctx context.Context, m machine, python string) string {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, python, "-c", "import site; print(site.getuserbase())").Output()
	if err != nil {
		return ""
	}
	for len(out) > 0 && (out[len(out)-1] == '\n' || out[len(out)-1] == '\r') {
		out = out[:len(out)-1]
	}
	return string(out)
}
