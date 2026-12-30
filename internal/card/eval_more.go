package card

import (
	"fmt"
	"strings"

	"github.com/midagedev/toktape/internal/eval/toolcall"
	"github.com/midagedev/toktape/internal/tape"
)

// evalParallel says how many items were in flight, nil for a run that asked
// one at a time. The number qualifies the scores: a server that batches
// streams may answer differently than one stream at a time.
func evalParallel(s *tape.RunSummary) []string {
	if s.Concurrency <= 1 {
		return nil
	}
	return field("Parallel", speedLabelW, " · ", fmt.Sprintf("%d items in flight", s.Concurrency), "a batching server may answer differently than at 1")
}

// toolsLines are the lines the tools suite adds under its rows: how many items
// were wrong, and for each failure code its count with the families it is from.
func toolsLines(e *tape.EvalSummary) []string {
	var all *tape.EvalSuiteSummary
	var families []tape.EvalSuiteSummary
	for i, s := range e.Suites {
		switch {
		case s.Suite != "tools":
		case s.Family == "":
			all = &e.Suites[i]
		default:
			families = append(families, s)
		}
	}
	if all == nil || all.N == 0 {
		return nil
	}
	parts := []string{fmt.Sprintf("tools: %d of %d wrong", all.N-all.Correct, all.N)}
	for _, code := range toolcall.Codes {
		n := int(all.Metrics[toolcall.MetricFail+code])
		if n == 0 {
			continue
		}
		var from []string
		for _, f := range families {
			if k := int(f.Metrics[toolcall.MetricFail+code]); k > 0 {
				from = append(from, fmt.Sprintf("%s %d", f.Family, k))
			}
		}
		parts = append(parts, fmt.Sprintf("%s %d (%s)", code, n, strings.Join(from, ", ")))
	}
	return wrapMarked("", strings.Join(parts, " · "))
}
