// Package agent is toktape's agent coding suite: an episode loop that gives a
// model four tools (write_file, read_file, shell, done) over any
// OpenAI-compatible server, a ladder of original tasks whose hidden checkers
// judge the final workspace and never the transcript, and the aggregation of
// the episodes into tape records.
//
// The package does not import internal/eval: the lead wires the suite into
// `toktape eval`, and that wiring must be free to live in eval. The two
// things this package would take from eval (the Wilson interval and the
// sandbox) are a function the caller passes in (WilsonFunc) and a small
// episode sandbox of its own (env*.go), which holds a workspace across calls
// where eval's holds one stdin program.
package agent
