package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func noTool(string) (string, error) { return "", errors.New("not found") }

func TestOpenEnvRefusesWithoutASandbox(t *testing.T) {
	probe := func(context.Context, string, ...string) error { return errors.New("no") }
	mac := machine{goos: "darwin", euid: 501, lookPath: noTool, probe: probe}
	if _, _, err := openEnv(context.Background(), EnvConfig{WorkRoot: t.TempDir()}, mac); !errors.Is(err, ErrNoSandbox) || !strings.Contains(err.Error(), "container tool") {
		t.Errorf("macOS with no container tool: %v", err)
	}
	if _, _, err := openEnv(context.Background(), EnvConfig{Mode: "userns", WorkRoot: t.TempDir()}, mac); !errors.Is(err, ErrNoSandbox) || !strings.Contains(err.Error(), "needs Linux") {
		t.Errorf("--sandbox userns on macOS: %v", err)
	}
	linux := machine{goos: "linux", euid: 1000, lookPath: noTool, probe: probe}
	if _, _, err := openEnv(context.Background(), EnvConfig{WorkRoot: t.TempDir()}, linux); !errors.Is(err, ErrNoSandbox) {
		t.Errorf("Linux with neither: %v", err)
	}
	if _, _, err := openEnv(context.Background(), EnvConfig{Mode: "bogus", WorkRoot: t.TempDir()}, linux); err == nil || errors.Is(err, ErrNoSandbox) {
		t.Errorf("a bad --sandbox value is a usage error: %v", err)
	}
}

func TestContainerArgsIsolate(t *testing.T) {
	args := strings.Join(containerArgs("n", "img", "501:20", RunSpec{Work: "/w", Check: "/c", WorkRO: true, Script: "echo hi", Env: []string{"A=b"}}), " ")
	for _, want := range []string{"--network none", "--read-only", "--cap-drop ALL", "--pull never", "--user 501:20", "-v /w:/work:ro", "-v /c:/check:ro", "-e A=b", "-w /work img sh -c echo hi"} {
		if !strings.Contains(args, want) {
			t.Errorf("container args lack %q: %s", want, args)
		}
	}
	rw := strings.Join(containerArgs("n", "img", "1:1", RunSpec{Work: "/w", Script: "x"}), " ")
	if !strings.Contains(rw, "-v /w:/work ") || strings.Contains(rw, ":/check") {
		t.Errorf("the shell's run binds the workspace read-write and no checker: %s", rw)
	}
}

func TestNamespaceArgs(t *testing.T) {
	user := fmt.Sprint(namespaceArgs(&namespaceEnv{prlimit: "prlimit", unshare: "unshare", sh: "sh"}, "echo hi"))
	if !strings.Contains(user, "unshare -rn sh -c echo hi") {
		t.Errorf("user namespace args: %s", user)
	}
	root := fmt.Sprint(namespaceArgs(&namespaceEnv{prlimit: "prlimit", unshare: "unshare", sh: "sh", setpriv: "setpriv"}, "x"))
	if !strings.Contains(root, "unshare -n setpriv --reuid=65534") {
		t.Errorf("root args: %s", root)
	}
}

func TestHostEnvRunsAndTimesOut(t *testing.T) {
	dir := t.TempDir()
	res, err := UnsandboxedEnv().Run(context.Background(), RunSpec{Work: dir, Script: "echo out; echo err >&2; exit 3", Timeout: 5e9})
	if err != nil || res.ExitCode != 3 || res.Output != "out\nerr\n" {
		t.Errorf("%+v %v", res, err)
	}
	res, err = UnsandboxedEnv().Run(context.Background(), RunSpec{Work: dir, Script: "sleep 30", Timeout: 200e6})
	if err != nil || !res.TimedOut {
		t.Errorf("%+v %v", res, err)
	}
}
