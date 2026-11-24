package eval

import (
	"strings"
	"testing"
)

// The want program is modelbench's build_program printed for this item.
func TestBuildProgramMatchesModelbench(t *testing.T) {
	it := HEItem{
		Prompt:     "import math\n\ndef f(x):\n    \"\"\"first\"\"\"\n\ndef helper(x):\n    return x\n\ndef f(x):\n    \"\"\"d\"\"\"\n",
		EntryPoint: "f",
	}
	src := "from __future__ import annotations\ndef f(x):\n    return x\n"
	test := "def check(candidate):\n    assert candidate(1) == 1\n"
	want := "from __future__ import annotations\ntry:\n    import numpy, numpy.testing  # the plus tests use both (testing runs lscpu on import): before the guard\nexcept Exception:\n    pass\nimport os as _os, shutil as _shutil, subprocess as _subprocess\nfor _n in (\"system\", \"remove\", \"unlink\", \"rmdir\", \"removedirs\", \"rename\", \"renames\", \"replace\",\n           \"kill\", \"killpg\", \"fork\", \"forkpty\", \"chmod\", \"chown\", \"truncate\"):\n    if hasattr(_os, _n):\n        setattr(_os, _n, None)\n_shutil.rmtree = _shutil.move = _shutil.chown = None\n_subprocess.Popen = None\nimport math\n\ndef f(x):\n    \"\"\"first\"\"\"\n\ndef helper(x):\n    return x\n\n\n\ndef f(x):\n    return x\n\n\ndef check(candidate):\n    assert candidate(1) == 1\n\n\ncheck(f)\nprint('MB_OK_x')\n"
	if got := BuildProgram(it, src, test, "MB_OK_x"); got != want {
		t.Errorf("BuildProgram:\n got %q\nwant %q", got, want)
	}
}

func TestEntryHeaderIsThePromptUpToTheLastEntryDef(t *testing.T) {
	p := "import math\n\ndef f(x):\n    pass\n\ndef helper(x):\n    return x\n\ndef f(x):\n    pass\n"
	if got, want := entryHeader(p, "f"), "import math\n\ndef f(x):\n    pass\n\ndef helper(x):\n    return x\n\n"; got != want {
		t.Errorf("entryHeader = %q, want %q", got, want)
	}
	// `def fx` is not `def f`: the \b of the pattern
	if got := entryHeader("def fx(x):\n    pass\n", "f"); got != "def fx(x):\n    pass\n" {
		t.Errorf("entryHeader matched a longer name: %q", got)
	}
}

func TestNewMarkerIsFreshAndPlain(t *testing.T) {
	a, b := NewMarker(), NewMarker()
	if a == b || !strings.HasPrefix(a, "MB_OK_") || len(a) != len("MB_OK_")+32 {
		t.Errorf("markers %q and %q", a, b)
	}
}

func TestOutcomeOf(t *testing.T) {
	const m = "MB_OK_x"
	for _, c := range []struct {
		name string
		r    RunResult
		want TestOutcome
	}{
		{"pass", RunResult{Stdout: "noise\n" + m + "\n"}, TestOutcome{true, "pass"}},
		{"timeout beats a marker", RunResult{TimedOut: true, Stdout: m}, TestOutcome{false, "timeout"}},
		{"an exit before the tests finish", RunResult{ExitCode: 0, Stdout: "hello"}, TestOutcome{false, "fail: exited before the tests finished (no completion marker)"}},
		{"a marker with a failing exit is no pass", RunResult{ExitCode: 1, Stdout: m, Stderr: "AssertionError\n"}, TestOutcome{false, "fail: rc=1 AssertionError"}},
		// str.splitlines() ends a line at \r, \x0b and the like, not only at \n
		{"python's splitlines", RunResult{ExitCode: 2, Stderr: "a\r\nb\x0bc\n\n  \n"}, TestOutcome{false, "fail: rc=2 c"}},
		{"no stderr", RunResult{ExitCode: -9}, TestOutcome{false, "fail: rc=-9 "}},
		{"the last line is cut at 200 characters", RunResult{ExitCode: 1, Stderr: strings.Repeat("é", 300)}, TestOutcome{false, "fail: rc=1 " + strings.Repeat("é", 200)}},
	} {
		if got := OutcomeOf(c.r, m); got != c.want {
			t.Errorf("%s: OutcomeOf = %+v, want %+v", c.name, got, c.want)
		}
	}
}
