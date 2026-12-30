package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func goos() string { return runtime.GOOS }

// removeContainer stops a container by name; the kill of the docker client
// does not reach it.
func removeContainer(bin, name string) {
	rm, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = exec.CommandContext(rm, bin, "rm", "-f", name).Run()
}

// chownTree gives a directory tree to a user. Only the root case needs it: the
// container's and the namespace's scripts run as nobody, and the host-side
// tools wrote as root.
func chownTree(dir string, uid int) error {
	return filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, uid)
	})
}

// namespaceEnv is the Linux sandbox without a container tool: each script
// runs under `unshare -n`, a network namespace with no interface. As root the
// script is dropped to nobody with setpriv; as anyone else `unshare -rn` also
// makes a user namespace, in which the invoking user is root and no more than
// itself outside it. prlimit caps the file size, the core size and the
// address space. Unlike a container the script can read what the invoking
// user can read; that is eval's userns-nonet trade, taken again.
type namespaceEnv struct {
	kind                 string
	unshare, prlimit, sh string
	setpriv              string // "" unless running as root
	// pythonDir holds the python3 --python named, first on the script's PATH;
	// "" leaves the PATH's own.
	pythonDir string
}

func (n *namespaceEnv) Kind() string { return n.kind }

// namespaceArgs is the command line of one script.
func namespaceArgs(n *namespaceEnv, script string) []string {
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
	return append(args, n.sh, "-c", script)
}

func (n *namespaceEnv) Run(ctx context.Context, s RunSpec) (Result, error) {
	if n.setpriv != "" {
		if err := chownTree(s.Work, 65534); err != nil {
			return Result{}, fmt.Errorf("giving the script the workspace: %w", err)
		}
	}
	home, err := os.MkdirTemp("", "toktape-agent-ns-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(home)
	if n.setpriv != "" {
		if err := os.Chown(home, 65534, 65534); err != nil {
			return Result{}, err
		}
	}
	args := namespaceArgs(n, s.Script)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = s.Work
	cmd.Env = scriptEnv(s, s.Work, s.Check, home)
	if n.pythonDir != "" {
		cmd.Env = append(cmd.Env, "PATH="+n.pythonDir+string(os.PathListSeparator)+os.Getenv("PATH")) // the last PATH wins
	}
	// A namespace sandbox cannot bind a directory read-only: the checker's
	// workspace stays writable, and the checker copies it before it runs
	// anything of the model's.
	return runBounded(ctx, cmd, s.Timeout, nil)
}

// pythonShim makes a directory under root whose python3 runs the interpreter
// at path, and returns it. It is a script and not a link: an interpreter of a
// virtual environment finds its packages by the path it was started from. The
// directory is named by the path, so runs side by side with other interpreters
// do not share one.
func pythonShim(root, path string) (string, error) {
	sum := sha256.Sum256([]byte(path))
	dir := filepath.Join(root, "python-"+hex.EncodeToString(sum[:6]))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, "new-")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) // gone once renamed
	_, err = fmt.Fprintf(tmp, "#!/bin/sh\nexec '%s' \"$@\"\n", strings.ReplaceAll(path, "'", `'\''`))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, "python3"))
	}
	return dir, err
}

// openNamespace is the Linux sandbox without a container tool. python is the
// interpreter asked for ("" is python3), and root where its shim is written.
func openNamespace(ctx context.Context, m machine, python, root string) (Env, error) {
	n := &namespaceEnv{}
	if python == "" {
		python = "python3"
	}
	var pythonPath string
	for _, need := range []struct {
		name string
		into *string
	}{{"unshare", &n.unshare}, {"prlimit", &n.prlimit}, {"sh", &n.sh}, {python, &pythonPath}} {
		path, err := m.lookPath(need.name)
		if err != nil {
			return nil, fmt.Errorf("no %s on the PATH", need.name)
		}
		*need.into = path
	}
	if python != "python3" {
		abs, err := filepath.Abs(pythonPath)
		if err != nil {
			return nil, err
		}
		if n.pythonDir, err = pythonShim(root, abs); err != nil {
			return nil, fmt.Errorf("making %s the scripts' python3: %w", python, err)
		}
	}
	if m.euid == 0 {
		path, err := m.lookPath("setpriv")
		if err != nil {
			return nil, fmt.Errorf("toktape runs as root and there is no setpriv (util-linux) to drop the script to nobody; run toktape as an ordinary user or install it")
		}
		n.setpriv, n.kind = path, EnvNobodyNoNet
		if err := m.probe(ctx, n.unshare, "-n", path, "--reuid=65534", "--regid=65534", "--clear-groups", "true"); err != nil {
			return nil, fmt.Errorf("`unshare -n` and setpriv do not work here (%v)", err)
		}
	} else {
		n.kind = EnvUserNSNoNet
		if err := m.probe(ctx, n.unshare, "-rn", "true"); err != nil {
			return nil, fmt.Errorf("`unshare -rn` does not work here (%v): unprivileged user namespaces are off", err)
		}
	}
	return n, nil
}
