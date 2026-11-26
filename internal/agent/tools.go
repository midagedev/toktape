package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// The four tools, and the only four.
const (
	ToolWriteFile = "write_file"
	ToolReadFile  = "read_file"
	ToolShell     = "shell"
	ToolDone      = "done"
)

// What a tool returns and takes, as the model is told.
const (
	shellTimeout   = 10 * time.Second
	shellTailBytes = 4 << 10
	readMaxBytes   = 64 << 10
)

// toolSpec is one tool's schema: its required string arguments, in order.
type toolSpec struct {
	name, doc string
	args      [][2]string // name, doc
}

var toolSpecs = []toolSpec{
	{ToolWriteFile, "Write a file in the workspace, replacing it if it exists. Missing parent directories are created. The content is written byte for byte.",
		[][2]string{{"path", "relative path inside the workspace"}, {"content", "the whole new content of the file"}}},
	{ToolReadFile, "Read a file in the workspace.",
		[][2]string{{"path", "relative path inside the workspace"}}},
	{ToolShell, "Run a shell command (sh -c) in the workspace directory. It has no network and ends after 10 seconds. You get the last 4 KiB of its output and its exit code.",
		[][2]string{{"cmd", "the command line"}}},
	{ToolDone, "Say the task is finished. The workspace is checked after this call, and the episode ends.",
		[][2]string{{"summary", "one line on what you did"}}},
}

// ToolsJSON is the `tools` array every request carries.
func ToolsJSON() json.RawMessage {
	type param struct {
		Type        string `json:"type"`
		Description string `json:"description"`
	}
	type params struct {
		Type       string           `json:"type"`
		Properties map[string]param `json:"properties"`
		Required   []string         `json:"required"`
	}
	type fn struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Parameters  params `json:"parameters"`
	}
	type tool struct {
		Type     string `json:"type"`
		Function fn     `json:"function"`
	}
	var tools []tool
	for _, s := range toolSpecs {
		p := params{Type: "object", Properties: map[string]param{}}
		for _, a := range s.args {
			p.Properties[a[0]] = param{"string", a[1]}
			p.Required = append(p.Required, a[0])
		}
		tools = append(tools, tool{"function", fn{s.name, s.doc, p}})
	}
	b, err := json.Marshal(tools)
	if err != nil {
		panic(fmt.Sprintf("agent: tools: %v", err)) // strings only
	}
	return b
}

// SystemPrompt is the one system message of every episode. Its sha256 is
// recorded on the suite summary: a changed word is a different suite.
const SystemPrompt = `You are a coding agent working in a sandboxed workspace directory. You have four tools: write_file, read_file, shell and done. All paths are relative to the workspace; absolute paths and .. are refused. The shell has Python 3 (standard library only) and the usual coreutils, and no network. Do the task with the tools, check your work by running it, and call done with a one-line summary when the files are in place. Do not call done before the work is finished: the workspace is checked once, after done.`

// callCheck is a call read against the schema: how far it got, and what the
// model is told when it did not get all the way.
type callCheck struct {
	validity string
	msg      string // the error result for a call that is not CallExecuted
	args     map[string]string
}

// checkCall reads one call the way the loop does: a name that is no tool, or
// arguments that are not JSON, is malformed; JSON that is not an object of
// strings for the required names is a schema error. (A path that leaves the
// workspace is not decided here; the tool refuses it.)
func checkCall(name, rawArgs string) callCheck {
	var spec *toolSpec
	for i := range toolSpecs {
		if toolSpecs[i].name == name {
			spec = &toolSpecs[i]
		}
	}
	if spec == nil {
		return callCheck{validity: tape.CallMalformed, msg: fmt.Sprintf("error: no tool named %q; the tools are write_file, read_file, shell and done", name)}
	}
	var v any
	if err := json.Unmarshal([]byte(rawArgs), &v); err != nil {
		return callCheck{validity: tape.CallMalformed, msg: fmt.Sprintf("error: the arguments of %s are not valid JSON (%v); send one JSON object", name, err)}
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return callCheck{validity: tape.CallSchema, msg: fmt.Sprintf("error: the arguments of %s must be a JSON object", name)}
	}
	got := map[string]string{}
	for _, a := range spec.args {
		raw, present := obj[a[0]]
		if !present {
			return callCheck{validity: tape.CallSchema, msg: fmt.Sprintf("error: %s needs the argument %q (a string)", name, a[0])}
		}
		s, isString := raw.(string)
		if !isString {
			return callCheck{validity: tape.CallSchema, msg: fmt.Sprintf("error: the argument %q of %s must be a string", a[0], name)}
		}
		got[a[0]] = s
	}
	return callCheck{validity: tape.CallExecuted, args: got}
}

// errOutside marks a path the workspace does not hold.
var errOutside = errors.New("outside the workspace")

// cleanPath is a path the model gave, made relative and inside: an empty,
// absolute or .. path is refused.
func cleanPath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: the path is empty", errOutside)
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || (len(p) > 1 && p[1] == ':') {
		return "", fmt.Errorf("%w: %q is absolute", errOutside, p)
	}
	for _, part := range strings.Split(strings.ReplaceAll(p, `\`, "/"), "/") {
		if part == ".." {
			return "", fmt.Errorf("%w: %q has a .. component", errOutside, p)
		}
	}
	c := path.Clean(strings.ReplaceAll(p, `\`, "/"))
	if c == "." {
		return "", fmt.Errorf("%w: %q is the workspace itself", errOutside, p)
	}
	return c, nil
}

// toolRun is one executed call.
type toolRun struct {
	validity string // CallExecuted or CallRefused
	result   string
	elapsed  time.Duration
}

// toolbox runs the tools on one workspace. The file tools go through os.Root,
// which refuses a path whose symlinks leave the workspace, so
// `shell("ln -s / x")` then `write_file("x/y")` does not write the host's /.
type toolbox struct {
	root *os.Root
	dir  string
	env  Env
	// check is the directory bound read-only beside the workspace for the
	// shell too ("" none); the shell has no use for it, so it is not bound.
}

func (t *toolbox) run(ctx context.Context, name string, args map[string]string) toolRun {
	start := time.Now()
	r := t.dispatch(ctx, name, args)
	r.elapsed = time.Since(start)
	return r
}

func (t *toolbox) dispatch(ctx context.Context, name string, args map[string]string) toolRun {
	switch name {
	case ToolWriteFile:
		p, err := cleanPath(args["path"])
		if err != nil {
			return refused(err)
		}
		if dir := path.Dir(p); dir != "." {
			if err := t.root.MkdirAll(dir, 0o755); err != nil {
				return fileError(err)
			}
		}
		if err := t.root.WriteFile(p, []byte(args["content"]), 0o644); err != nil {
			return fileError(err)
		}
		return toolRun{validity: tape.CallExecuted, result: fmt.Sprintf("wrote %d bytes to %s", len(args["content"]), p)}
	case ToolReadFile:
		p, err := cleanPath(args["path"])
		if err != nil {
			return refused(err)
		}
		f, err := t.root.Open(p)
		if err != nil {
			return fileError(err)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, readMaxBytes+1))
		if err != nil {
			return fileError(err)
		}
		if len(b) > readMaxBytes {
			return toolRun{validity: tape.CallExecuted, result: strings.ToValidUTF8(string(b[:readMaxBytes]), "�") + "\n[truncated at 64 KiB]"}
		}
		return toolRun{validity: tape.CallExecuted, result: strings.ToValidUTF8(string(b), "�")}
	case ToolShell:
		res, err := t.env.Run(ctx, RunSpec{Work: t.dir, Script: args["cmd"], Timeout: shellTimeout})
		if err != nil {
			return toolRun{validity: tape.CallExecuted, result: "error: the shell could not run: " + err.Error()}
		}
		return toolRun{validity: tape.CallExecuted, result: shellResult(res)}
	case ToolDone:
		return toolRun{validity: tape.CallExecuted, result: "ok"}
	}
	return toolRun{validity: tape.CallMalformed, result: "error: no such tool"} // checkCall let a name through
}

func refused(err error) toolRun {
	return toolRun{validity: tape.CallRefused, result: "error: path refused, " + err.Error() + "; use a relative path inside the workspace"}
}

// fileError is a file tool's failure: a path that escapes through a symlink is
// a refusal, anything else (no such file, a directory) the tool's own error.
func fileError(err error) toolRun {
	if strings.Contains(err.Error(), "escapes from parent") {
		return refused(fmt.Errorf("%w: a symbolic link leaves it", errOutside))
	}
	return toolRun{validity: tape.CallExecuted, result: "error: " + cleanFileError(err)}
}

func cleanFileError(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Op + " " + pe.Path + ": " + pe.Err.Error()
	}
	return err.Error()
}

// shellResult is what the model reads of a shell run: the last 4 KiB of the
// output, then how it ended.
func shellResult(r Result) string {
	out := r.Output
	cut := false
	if len(out) > shellTailBytes {
		out, cut = strings.ToValidUTF8(out[len(out)-shellTailBytes:], "�"), true
	}
	var b strings.Builder
	if cut {
		b.WriteString("[output cut to the last 4 KiB]\n")
	}
	b.WriteString(out)
	if out != "" && !strings.HasSuffix(out, "\n") {
		b.WriteString("\n")
	}
	switch {
	case r.TimedOut:
		b.WriteString("[timed out after 10 s]")
	default:
		fmt.Fprintf(&b, "[exit code %d]", r.ExitCode)
	}
	return b.String()
}
