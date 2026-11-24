package eval

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// prelude runs before the model's code. It imports numpy (the plus tests use
// it, and numpy.testing runs lscpu on import) while subprocess is still whole,
// then removes the destructive os, shutil and subprocess calls, evalplus's
// reliability guard in spirit. It is not the sandbox: the sandbox is the
// container or the namespace the program runs in, and this only keeps a
// confused solution from deleting its own temp directory.
const prelude = `try:
    import numpy, numpy.testing  # the plus tests use both (testing runs lscpu on import): before the guard
except Exception:
    pass
import os as _os, shutil as _shutil, subprocess as _subprocess
for _n in ("system", "remove", "unlink", "rmdir", "removedirs", "rename", "renames", "replace",
           "kill", "killpg", "fork", "forkpty", "chmod", "chown", "truncate"):
    if hasattr(_os, _n):
        setattr(_os, _n, None)
_shutil.rmtree = _shutil.move = _shutil.chown = None
_subprocess.Popen = None
`

var futureRE = regexp.MustCompile(`(?m)^from __future__ import .*$`)

// entryHeader is the prompt up to its last top-level `def <entry point>`: the
// imports and helper functions the task defines, which the model's code may
// call.
func entryHeader(prompt, entryPoint string) string {
	re := regexp.MustCompile(`(?m)^def ` + regexp.QuoteMeta(entryPoint) + `\b`)
	locs := re.FindAllStringIndex(prompt, -1)
	if len(locs) == 0 {
		return prompt
	}
	return prompt[:locs[len(locs)-1][0]]
}

// BuildProgram is the file to run: the __future__ lines hoisted to the top,
// the guard, the task's header, the code, the tests, check(entry point) and
// the marker print (an exit() in the code cannot fake a pass).
func BuildProgram(it HEItem, source, test, marker string) string {
	futures := futureRE.FindAllString(source, -1)
	code := futureRE.ReplaceAllString(source, "")
	return strings.Join(futures, "\n") + "\n" + prelude + entryHeader(it.Prompt, it.EntryPoint) + "\n" +
		code + "\n\n" + test + "\n\ncheck(" + it.EntryPoint + ")\nprint(" + pyRepr(marker) + ")\n"
}

// pyRepr is repr() of a marker, which is ASCII letters, digits and
// underscores: single quotes around it.
func pyRepr(s string) string { return "'" + s + "'" }

// NewMarker is a fresh completion marker: a program that prints it ran its
// tests to the end.
func NewMarker() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("eval: no randomness for a marker: %v", err))
	}
	return "MB_OK_" + hex.EncodeToString(b[:])
}

// TestOutcome is one test set's result on one reply.
type TestOutcome struct {
	Pass bool
	// Status is "pass", "timeout" or "fail: <why>".
	Status string
}

// Status of a test run that did not pass.
const statusTimeout = "timeout"

// OutcomeOf reads a finished run the way the harness does: the marker on
// stdout with exit code 0 is the only pass.
func OutcomeOf(r RunResult, marker string) TestOutcome {
	switch {
	case r.TimedOut:
		return TestOutcome{false, statusTimeout}
	case r.ExitCode == 0 && strings.Contains(r.Stdout, marker):
		return TestOutcome{true, "pass"}
	case r.ExitCode == 0:
		return TestOutcome{false, "fail: exited before the tests finished (no completion marker)"}
	}
	last := ""
	for _, ln := range pySplitLines(pyStrip(r.Stderr)) {
		if pyStrip(ln) != "" {
			last = ln
		}
	}
	if utf8.RuneCountInString(last) > 200 {
		last = string([]rune(last)[:200])
	}
	return TestOutcome{false, fmt.Sprintf("fail: rc=%d %s", r.ExitCode, last)}
}

// pySplitLines is Python's str.splitlines(): a line ends at \n, \r, \r\n and
// at the vertical tab, form feed, file, group and record separators, NEL, and
// the line and paragraph separators.
func pySplitLines(s string) []string {
	var lines []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			lines = append(lines, string(rs[start:i]))
			if rs[i] == '\r' && i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		lines = append(lines, string(rs[start:]))
	}
	return lines
}
