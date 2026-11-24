package eval

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeMachine answers lookPath for the names in have and probe by the table.
func fakeMachine(goos string, euid int, have []string, probe func(name string, args ...string) error) machine {
	return machine{
		goos: goos, euid: euid,
		lookPath: func(n string) (string, error) {
			for _, h := range have {
				if h == n {
					return "/fake/" + n, nil
				}
			}
			return "", fmt.Errorf("%s: not found", n)
		},
		probe: func(_ context.Context, name string, args ...string) error {
			if probe == nil {
				return nil
			}
			return probe(name, args...)
		},
	}
}

func TestOpenSandboxRefusesByName(t *testing.T) {
	infoFails := func(name string, args ...string) error {
		if len(args) > 0 && args[0] == "info" {
			return errors.New("Cannot connect to the Docker daemon")
		}
		return nil
	}
	imageMissing := func(name string, args ...string) error {
		if len(args) > 1 && args[0] == "image" {
			return errors.New("exit status 1")
		}
		return nil
	}
	nothing := func(name string, args ...string) error { return errors.New("not permitted") }
	for _, c := range []struct {
		name string
		cfg  SandboxConfig
		m    machine
		want []string // all in the error
	}{
		{"macOS with no container tool", SandboxConfig{}, fakeMachine("darwin", 501, nil, nil),
			[]string{"no sandbox for model-written code", "darwin has no network namespace", "docker or podman", "no docker or podman on the PATH"}},
		{"macOS with a daemon that does not answer", SandboxConfig{}, fakeMachine("darwin", 501, []string{"docker"}, infoFails),
			[]string{"darwin has no network namespace", "docker is installed but does not answer", "Cannot connect to the Docker daemon"}},
		{"macOS with docker but no image", SandboxConfig{}, fakeMachine("darwin", 501, []string{"docker"}, imageMissing),
			[]string{"darwin has no network namespace", `container image "toktape-eval" is not here`, "docker build -t toktape-eval", "--sandbox-image"}},
		{"--sandbox userns on macOS", SandboxConfig{Mode: "userns"}, fakeMachine("darwin", 501, []string{"docker"}, nil),
			[]string{"no sandbox for model-written code", "--sandbox userns needs Linux, this is darwin"}},
		{"--sandbox container without a tool", SandboxConfig{Mode: "container"}, fakeMachine("linux", 1000, []string{"unshare", "prlimit", "python3"}, nil),
			[]string{"no sandbox for model-written code", "--sandbox container", "no docker or podman on the PATH"}},
		{"Linux without unshare", SandboxConfig{}, fakeMachine("linux", 1000, []string{"prlimit", "python3"}, nil),
			[]string{"no sandbox for model-written code", "no unshare on the PATH (util-linux)"}},
		{"Linux without prlimit", SandboxConfig{}, fakeMachine("linux", 1000, []string{"unshare", "python3"}, nil),
			[]string{"no prlimit on the PATH (util-linux)"}},
		{"Linux without the interpreter", SandboxConfig{Python: "pypy3"}, fakeMachine("linux", 1000, []string{"unshare", "prlimit"}, nil),
			[]string{"no pypy3 on the PATH (--python names the interpreter)"}},
		{"Linux root without setpriv", SandboxConfig{}, fakeMachine("linux", 0, []string{"unshare", "prlimit", "python3"}, nil),
			[]string{"runs as root and there is no setpriv", "nobody"}},
		{"Linux with user namespaces off", SandboxConfig{}, fakeMachine("linux", 1000, []string{"unshare", "prlimit", "python3"}, nothing),
			[]string{"`unshare -rn` does not work here", "unprivileged user namespaces are off"}},
		{"Linux root where unshare -n is refused", SandboxConfig{}, fakeMachine("linux", 0, []string{"unshare", "prlimit", "python3", "setpriv"}, nothing),
			[]string{"`unshare -n` and setpriv do not work here"}},
	} {
		sb, err := openSandbox(context.Background(), c.cfg, c.m)
		if sb != nil || !errors.Is(err, ErrNoSandbox) {
			t.Errorf("%s: sandbox %v err %v, want an ErrNoSandbox refusal", c.name, sb != nil, err)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: error lacks %q:\n  %v", c.name, w, err)
			}
		}
	}
}

func TestOpenSandboxRejectsAnUnknownMode(t *testing.T) {
	_, err := openSandbox(context.Background(), SandboxConfig{Mode: "bare"}, fakeMachine("linux", 1000, nil, nil))
	if err == nil || errors.Is(err, ErrNoSandbox) || !strings.Contains(err.Error(), `--sandbox "bare"`) {
		t.Errorf("err = %v", err)
	}
}

func TestOpenContainerPrefersDockerThenPodman(t *testing.T) {
	var probed []string
	m := fakeMachine("linux", 1000, []string{"docker", "podman"}, func(name string, args ...string) error {
		probed = append(probed, name+" "+args[0])
		if strings.HasSuffix(name, "docker") && args[0] == "info" {
			return errors.New("daemon down")
		}
		return nil
	})
	sb, err := openContainer(context.Background(), SandboxConfig{Image: "img"}, m)
	if err != nil {
		t.Fatal(err)
	}
	if c := sb.(*containerSandbox); c.bin != "/fake/podman" || c.image != "img" {
		t.Errorf("sandbox %+v", c)
	}
	if got := strings.Join(probed, ","); got != "/fake/docker info,/fake/podman info,/fake/podman image" {
		t.Errorf("probes %s", got)
	}
}

func TestCheckNumpyRefusesAnInterpreterWithoutIt(t *testing.T) {
	ok := &fakeSandbox{kind: SandboxContainer, run: func(string) (RunResult, error) { return RunResult{}, nil }}
	if sb, err := checkNumpy(context.Background(), ok); err != nil || sb != ok {
		t.Errorf("a sandbox with numpy: %v", err)
	}
	if got := ok.runs[0]; got != "import numpy, numpy.testing\n" {
		t.Errorf("the check ran %q", got)
	}
	no := &fakeSandbox{kind: SandboxContainer, run: func(string) (RunResult, error) {
		return RunResult{ExitCode: 1, Stderr: "Traceback\nModuleNotFoundError: No module named 'numpy'\n"}, nil
	}}
	_, err := checkNumpy(context.Background(), no)
	if !errors.Is(err, ErrNoSandbox) || !strings.Contains(err.Error(), "No module named 'numpy'") || !strings.Contains(err.Error(), "163 of 164") || !strings.Contains(err.Error(), "docker build") {
		t.Errorf("container: %v", err)
	}
	ns := &fakeSandbox{kind: SandboxUserNSNoNet, run: func(string) (RunResult, error) { return RunResult{TimedOut: true}, nil }}
	if _, err = checkNumpy(context.Background(), ns); !errors.Is(err, ErrNoSandbox) || !strings.Contains(err.Error(), "--python") {
		t.Errorf("namespace: %v", err)
	}
	broken := &fakeSandbox{kind: SandboxContainer, run: func(string) (RunResult, error) { return RunResult{}, errors.New("daemon gone") }}
	if _, err = checkNumpy(context.Background(), broken); !errors.Is(err, ErrNoSandbox) || !strings.Contains(err.Error(), "daemon gone") {
		t.Errorf("a sandbox that cannot run: %v", err)
	}
}

// The container's command line is the isolation: each flag is a clause.
func TestContainerArgsAreTheIsolation(t *testing.T) {
	args := strings.Join(containerArgs("n", "img"), " ")
	for _, want := range []string{
		"--network none", "--read-only", "--cap-drop ALL", "--security-opt no-new-privileges", "--pull never",
		"--user 65534:65534", "--pids-limit 512", "--memory 4294967296 --memory-swap 4294967296",
		"--ulimit fsize=67108864", "--ulimit core=0", "--rm", "--name n", "-w /tmp", "img python3 -B -",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("container args lack %q: %s", want, args)
		}
	}
	for _, banned := range []string{" -v ", "--volume", "--mount", "--privileged", "--network host", "--cap-add", "--device"} {
		if strings.Contains(args, banned) {
			t.Errorf("container args hold %q: %s", banned, args)
		}
	}
	if !strings.HasSuffix(args, "img python3 -B -") {
		t.Errorf("the image and interpreter come last, the program on stdin: %s", args)
	}
}

func TestNamespaceArgs(t *testing.T) {
	user := strings.Join(namespaceArgs(&namespaceSandbox{unshare: "/u", prlimit: "/p", python: "/py"}), " ")
	if want := "/p --fsize=67108864 --core=0 --as=8589934592 /u -rn /py -B -"; user != want {
		t.Errorf("as a user:\n got %s\nwant %s", user, want)
	}
	root := strings.Join(namespaceArgs(&namespaceSandbox{unshare: "/u", prlimit: "/p", python: "/py", setpriv: "/sp"}), " ")
	if want := "/p --fsize=67108864 --core=0 --as=8589934592 /u -n /sp --reuid=65534 --regid=65534 --clear-groups --no-new-privs /py -B -"; root != want {
		t.Errorf("as root:\n got %s\nwant %s", root, want)
	}
}

// --- the sandboxes for real -------------------------------------------------

// dockerFor is a container sandbox over a local image that has python3, or a
// skip. The image is never pulled: TOKTAPE_EVAL_SANDBOX_IMAGE names one, else
// toktape-eval, else golang:1.26 is tried (it carries python3 but no numpy, so
// these tests run programs directly and never ask for numpy).
func dockerFor(t *testing.T) *containerSandbox {
	t.Helper()
	bin, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("no docker on the PATH")
	}
	if err := exec.Command(bin, "info").Run(); err != nil {
		t.Skip("docker does not answer: ", err)
	}
	images := []string{"toktape-eval", "golang:1.26"}
	if v := os.Getenv("TOKTAPE_EVAL_SANDBOX_IMAGE"); v != "" {
		images = []string{v}
	}
	for _, img := range images {
		if exec.Command(bin, "image", "inspect", img).Run() != nil {
			continue
		}
		sb := &containerSandbox{bin: bin, image: img}
		if res, err := sb.Run(context.Background(), "print(1)\n", time.Minute); err == nil && res.ExitCode == 0 {
			return sb
		}
	}
	t.Skipf("no local image with python3 among %v", images)
	return nil
}

func TestContainerSandboxRunsAProgramOnStdin(t *testing.T) {
	sb := dockerFor(t)
	res, err := sb.Run(context.Background(), "import os, sys\nprint('hello', os.getuid())\nsys.stderr.write('warn\\n')\nsys.exit(3)\n", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || res.TimedOut || !strings.Contains(res.Stdout, "hello 65534") || res.Stderr != "warn\n" {
		t.Errorf("result %+v: the program runs as nobody and its code, stdout and stderr come back", res)
	}
}

func TestContainerSandboxBlocksTheNetwork(t *testing.T) {
	sb := dockerFor(t)
	// a listener on the host's loopback and on every interface: a program with a
	// network could reach it (host.docker.internal) and a program without cannot
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
			accepted <- struct{}{}
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	prog := fmt.Sprintf(`import socket
for host in ("127.0.0.1", "host.docker.internal", "192.168.65.254", "1.1.1.1"):
    try:
        s = socket.create_connection((host, %d), timeout=3)
    except OSError as e:
        print("blocked", host, type(e).__name__)
    else:
        print("CONNECTED", host)
        raise SystemExit(7)
s = socket.socket()
try:
    s.bind(("0.0.0.0", 0))
    s.listen(1)
    print("listening on the container's own lo only")
except OSError as e:
    print("no bind", e)
`, port)
	res, err := sb.Run(context.Background(), prog, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || strings.Contains(res.Stdout, "CONNECTED") || strings.Count(res.Stdout, "blocked") != 4 {
		t.Errorf("a test that opens a socket must fail inside the sandbox: %+v", res)
	}
	select {
	case <-accepted:
		t.Errorf("the host listener saw a connection from the sandbox")
	default:
	}
	// and the container has no interface but its own loopback
	res, err = sb.Run(context.Background(), "print(open('/proc/net/dev').read())\n", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range strings.Split(res.Stdout, "\n")[2:] {
		if name := strings.TrimSpace(strings.SplitN(ln, ":", 2)[0]); name != "" && name != "lo" {
			t.Errorf("the container has an interface %q: %s", name, res.Stdout)
		}
	}
}

func TestContainerSandboxKillsAndRemovesATimedOutProgram(t *testing.T) {
	sb := dockerFor(t)
	start := time.Now()
	res, err := sb.Run(context.Background(), "while True:\n    pass\n", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || time.Since(start) > 60*time.Second {
		t.Errorf("result %+v after %v", res, time.Since(start))
	}
	out, _ := exec.Command(sb.bin, "ps", "-a", "--filter", fmt.Sprintf("name=toktape-eval-%d-", os.Getpid()), "--format", "{{.Names}}").Output()
	if strings.TrimSpace(string(out)) != "" {
		t.Errorf("a container outlived its timeout: %s", out)
	}
}

func TestContainerSandboxCapsMemoryAndKeepsTheRootReadOnly(t *testing.T) {
	sb := dockerFor(t)
	res, err := sb.Run(context.Background(), "x = bytearray(6 << 30)\nprint('allocated', len(x))\n", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode == 0 || strings.Contains(res.Stdout, "allocated") {
		t.Errorf("6 GiB under a 4 GiB cap must not succeed: %+v", res)
	}
	res, err = sb.Run(context.Background(), `import os
for p in ("/etc/toktape-probe", "/usr/toktape-probe"):
    try:
        open(p, "w").write("x")
        print("WROTE", p)
    except OSError as e:
        print("denied", p)
open("/tmp/ok", "w").write("x")
print("tmp ok")
`, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || strings.Contains(res.Stdout, "WROTE") || !strings.Contains(res.Stdout, "tmp ok") {
		t.Errorf("root must be read-only with a writable /tmp: %+v", res)
	}
}

func TestContainerSandboxReportsAToolFailureAsAnError(t *testing.T) {
	sb := dockerFor(t)
	bad := &containerSandbox{bin: sb.bin, image: "toktape-eval-no-such-image-" + fmt.Sprint(os.Getpid())}
	if _, err := bad.Run(context.Background(), "print(1)\n", time.Minute); err == nil {
		t.Error("a missing image (--pull never) is the sandbox failing, not a program's failure")
	}
}

// namespaceFor is a namespace sandbox for the machine the test runs on, or a
// skip: Linux only, and only where `unshare` is allowed.
func namespaceFor(t *testing.T) *namespaceSandbox {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("network namespaces are Linux's")
	}
	sb, err := openNamespace(context.Background(), SandboxConfig{Python: "python3"}, hostMachine())
	if err != nil {
		t.Skip("no namespace sandbox here: ", err)
	}
	return sb.(*namespaceSandbox)
}

func TestNamespaceSandboxBlocksTheNetworkAndLimitsTheProgram(t *testing.T) {
	sb := namespaceFor(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	res, err := sb.Run(context.Background(), fmt.Sprintf(`import socket, os
try:
    socket.create_connection(("127.0.0.1", %d), timeout=3)
except OSError as e:
    print("blocked", type(e).__name__)
else:
    print("CONNECTED")
    raise SystemExit(7)
print("uid", os.getuid())
`, port), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || strings.Contains(res.Stdout, "CONNECTED") || !strings.Contains(res.Stdout, "blocked") {
		t.Errorf("a test that opens a socket must fail inside the sandbox: %+v", res)
	}
	select {
	case <-accepted:
		t.Errorf("the host listener saw a connection from the sandbox")
	default:
	}
	if sb.kind == SandboxNobodyNoNet && !strings.Contains(res.Stdout, "uid 65534") {
		t.Errorf("as root the program runs as nobody: %s", res.Stdout)
	}
	res, err = sb.Run(context.Background(), "x = bytearray(10 << 30)\nprint('allocated')\n", time.Minute)
	if err != nil || res.ExitCode == 0 || strings.Contains(res.Stdout, "allocated") {
		t.Errorf("10 GiB over an 8 GiB address-space cap must fail: %+v %v", res, err)
	}
	start := time.Now()
	res, err = sb.Run(context.Background(), "while True:\n    pass\n", 2*time.Second)
	if err != nil || !res.TimedOut || time.Since(start) > 30*time.Second {
		t.Errorf("a loop must time out: %+v %v", res, err)
	}
}
