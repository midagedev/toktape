// Package agent is toktape's agent coding suite: an episode loop that gives a
// model four tools (write_file, read_file, shell, done) over any
// OpenAI-compatible server, a ladder of original tasks whose hidden checkers
// judge the final workspace and never the transcript, and the aggregation of
// the episodes into tape records.
//
// RunSuite is a whole run of it, from the server's address to the tape, and
// Compare reads several such tapes into one table; `toktape agent` is both.
//
// The package does not import internal/eval. What it would take from there (the
// Wilson interval, McNemar's test, the rule that fits max_tokens to a server)
// are functions the caller passes in (WilsonFunc, McNemarFunc, CapFunc), and
// the episode sandbox is its own (env*.go): it holds a workspace across calls
// where eval's holds one stdin program.
package agent
