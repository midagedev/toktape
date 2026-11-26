package agent

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// hostPython skips a test on a machine with no python3; the task self-test
// runs the checkers and the reference solutions on the host, which is safe
// because they are this repository's own code, never a model's.
func hostPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3 on the PATH: the task self-test runs the checkers on the host")
	}
}

func TestTaskSetLoads(t *testing.T) {
	tasks, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, tk := range tasks {
		count[tk.Family]++
		if tk.Canary != Canary {
			t.Errorf("%s: canary %q", tk.ID, tk.Canary)
		}
	}
	want := map[string]int{"tool-io": 5, "fix": 5, "spec": 6, "edit": 1, "shell": 1, "feature": 4, "investigate": 3, "build": 3}
	for f, n := range want {
		if count[f] != n {
			t.Errorf("family %s has %d tasks, the ladder has %d", f, count[f], n)
		}
	}
	// The ladder weighs the upper rungs: the floor is the 8 tasks of rungs 0
	// and 1, and the headline (rungs 2-4) has at least twice as many.
	rungs := map[int]int{}
	for _, tk := range tasks {
		rungs[tk.Rung]++
	}
	if floor := rungs[0] + rungs[1]; floor != 8 || len(tasks)-floor < 2*floor {
		t.Errorf("rungs %v: want a floor of 8 and an upper part of at least 16", rungs)
	}
	sha, err := SetSHA256()
	if err != nil || len(sha) != 64 {
		t.Errorf("SetSHA256 = %q, %v", sha, err)
	}
}

// TestSelfTest is FAIL-first built into the set: for every task and two seeds
// the checker fails on the untouched fixture, passes after the reference
// solution, and fails on each near miss the task names.
func TestSelfTest(t *testing.T) {
	hostPython(t)
	tasks, err := Tasks()
	if err != nil {
		t.Fatal(err)
	}
	env, root := UnsandboxedEnv(), t.TempDir()
	for _, tk := range tasks {
		for seed := uint64(0); seed < 2; seed++ {
			inst, err := tk.Instantiate(seed)
			if err != nil {
				t.Fatalf("%s seed %d: %v", tk.ID, seed, err)
			}
			name := tk.ID + "/" + string(rune('0'+seed))
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				v, _, err := RunSteps(ctx, env, root, inst, nil)
				if err != nil || v.Pass {
					t.Errorf("the untouched fixture: pass=%v err=%v (%s); a checker that passes an empty workspace measures nothing", v.Pass, err, v.Detail)
				}
				v, n, err := RunReference(ctx, env, root, inst)
				if err != nil || !v.Pass {
					t.Fatalf("the reference solution (%d steps): pass=%v err=%v detail=%q", n, v.Pass, err, v.Detail)
				}
				if (v.Total >= ManyChecks || tk.Checks > 0) && tk.Checks != v.Total {
					t.Errorf("task.json declares %d checks, the reference's checker ran %d: declare the count (rungs and partial credit read it)", tk.Checks, v.Total)
				}
				if tk.Family == "build" && (v.Total < 30 || v.Passed != v.Total) {
					t.Errorf("the build rung reports %d/%d checks; it must run at least 30 and pass all of them", v.Passed, v.Total)
				}
				for mn, steps := range inst.Mutants {
					v, _, err := RunSteps(ctx, env, root, inst, steps)
					if err != nil || v.Pass {
						t.Errorf("mutant %q: pass=%v err=%v; a near miss must fail", mn, v.Pass, err)
					}
				}
			})
		}
	}
}

func TestSeedsDiffer(t *testing.T) {
	tasks, _ := Tasks()
	for _, tk := range tasks {
		a, err := tk.Instantiate(0)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := tk.Instantiate(1)
		a2, _ := tk.Instantiate(0)
		if a.Prompt != a2.Prompt || len(a.Files) != len(a2.Files) {
			t.Errorf("%s: the same seed generated two different tasks", tk.ID)
		}
		same := a.Prompt == b.Prompt
		for p, c := range a.Files {
			if b.Files[p] != c {
				same = false
			}
		}
		for p, c := range a.Hidden {
			if b.Hidden[p] != c {
				same = false
			}
		}
		if same {
			t.Errorf("%s: seeds 0 and 1 generate the same task", tk.ID)
		}
	}
}

func TestEveryTaskFileCarriesTheCanary(t *testing.T) {
	var bad []string
	walkTasks(t, func(p string, b []byte) {
		if !strings.Contains(string(b), "canary GUID") {
			bad = append(bad, p)
		}
	})
	if len(bad) > 0 {
		t.Errorf("task files without the canary line: %v", bad)
	}
}

func TestToolIO2IsTheMotivatingFailure(t *testing.T) {
	tasks, _ := Tasks()
	for _, tk := range tasks {
		if tk.ID != "tool-io-2" {
			continue
		}
		for seed := uint64(0); seed < 4; seed++ {
			inst, _ := tk.Instantiate(seed)
			page := inst.Reference[0].Args["content"]
			if len(page) < 2500 || len(page) > 4200 {
				t.Errorf("seed %d: the page is %d bytes, want about 3 KB", seed, len(page))
			}
			for _, want := range []string{"<", ">", "</script>", "&amp;", `\"`} {
				if !strings.Contains(page, want) {
					t.Errorf("seed %d: the page lacks %q", seed, want)
				}
			}
		}
	}
}

func walkTasks(t *testing.T, fn func(path string, b []byte)) {
	t.Helper()
	err := fsWalk(taskFS, "tasks", fn)
	if err != nil {
		t.Fatal(err)
	}
}

// visibleRc runs the workspace's own tests after applying the write steps.
func visibleRc(t *testing.T, inst *Instance, steps []Step) int {
	t.Helper()
	dir := t.TempDir()
	if err := writeTree(dir, inst.Files); err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Tool == ToolWriteFile {
			if err := writeTree(dir, map[string]string{s.Args["path"]: s.Args["content"]}); err != nil {
				t.Fatal(err)
			}
		}
	}
	cmd := exec.Command("python3", "-B", "-m", "unittest")
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		t.Fatal(err)
	}
	return 0
}

// TestFixLadderShape holds the fix rungs to what they claim: the visible
// tests fail on the untouched fixture, and on the three-bug chain they pass
// after the first fix alone (so a model that stops at green is caught by the
// hidden tests only).
func TestFixLadderShape(t *testing.T) {
	hostPython(t)
	tasks, _ := Tasks()
	for _, tk := range tasks {
		if tk.Family != "fix" {
			continue
		}
		for seed := uint64(0); seed < 3; seed++ {
			inst, err := tk.Instantiate(seed)
			if err != nil {
				t.Fatal(err)
			}
			if rc := visibleRc(t, inst, nil); rc == 0 {
				t.Errorf("%s seed %d: the visible tests pass on the untouched fixture", tk.ID, seed)
			}
			if rc := visibleRc(t, inst, inst.Reference); rc != 0 {
				t.Errorf("%s seed %d: the visible tests fail after the reference solution (rc %d)", tk.ID, seed, rc)
			}
			if first, ok := inst.Mutants["first-bug-only"]; ok {
				if rc := visibleRc(t, inst, first); rc != 0 {
					t.Errorf("%s seed %d: the visible tests still fail after the first fix (rc %d), so they reveal more than one bug", tk.ID, seed, rc)
				}
			}
			if two, ok := inst.Mutants["two-of-three"]; ok {
				if rc := visibleRc(t, inst, two); rc != 0 {
					t.Errorf("%s seed %d: rc %d after two fixes", tk.ID, seed, rc)
				}
			}
		}
	}
}
