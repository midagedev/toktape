package card

import (
	"fmt"
	"strings"

	"github.com/midagedev/toktape/internal/bandwidth"
	"github.com/midagedev/toktape/internal/placement"
	"github.com/midagedev/toktape/internal/tape"
)

// ExplainCaveats prints every qualification the card can make, whether it
// fired, and the reading it was decided on.
//
// It exists because "why does this card not warn about X" and "where did this
// caveat come from" were questions that could only be answered by reading
// caveat.go with the tape open beside it — which is how the 5.6 tok/s prefill
// survived long enough for a human to find it. internal/bandwidth.Explain does
// the same job one layer down, and this is deliberately its shape: one line per
// check, the verdict, and the numbers behind the verdict, so a disagreement
// between two cards can be located rather than argued about.
//
// The predicates are the same calls Caveats makes, so a check that reads
// differently here than it decides there is impossible by construction — the
// reading printed is the input, not a second opinion.
//
// The verdict column is the caveat's severity when it fired and "no" when it
// did not, so the listing says not only that a check tripped but what it costs.
//
//	caveats of 20260914-070458-deepseek-v4-1-flash-q3-k
//	  streams_failed            no      0 failed of 2 streams
//	  cold_cache                Figure  cache label "cold", 5.8 maj faults/token
//	  short_prompt_for_prefill  Figure  30 prompt tokens, floor 100
//	  conditions_changed        Run     k10temp Tctl 69 → 84 °C
func ExplainCaveats(s *tape.RunSummary) string {
	if s == nil {
		s = &tape.RunSummary{}
	}
	fired := map[string]Caveat{}
	for _, c := range Caveats(s) {
		fired[c.Code] = c
	}

	t := s.Timings
	// Readings in caveatRank order, so the listing and the list agree about
	// what outranks what.
	readings := []struct{ code, reading string }{
		{CodeStreamsFailed, fmt.Sprintf("%d failed of %d streams",
			s.Aggregate.StreamsFailed, streamsSent(s))},
		// The timeline's peak beside the server's own slots figure it parts
		// from, both "?" on a tape older than the fields.
		{CodeStreamsNotConcurrent, fmt.Sprintf("peak_decoding_streams %s of %d sent at once, slots busy max %s",
			orUnknown(countOrEmpty(s.Aggregate.PeakDecodingStreams)), s.Concurrency,
			orUnknown(countOrEmpty(s.Aggregate.SlotsBusyMax)))},
		// The arithmetic behind ragged_aggregate: the aggregate beside N ×
		// per-stream, so "why did this card warn" is answered by the row.
		{CodeRaggedAggregate, fmt.Sprintf("aggregate %s, %d × %s each",
			formatRateUnit(s.Aggregate.AggregatePredictedPerSecond),
			streamsSent(s), formatRateUnit(s.Aggregate.PerStreamPredictedPerSecond))},
		{CodePlacementContradicted, placementContradictionReading(s)},
		{CodeBandwidthOverCeiling, bandwidthOverCeilingReading(s)},
		{CodeAnswerCut, fmt.Sprintf("%d of %d predicted tokens were reasoning",
			t.ReasoningN, t.PredictedN)},
		{CodeShortGeneration, fmt.Sprintf("predicted_n %d, recorded label %q, floor %d",
			t.PredictedN, t.DecodeLabel, tape.MinDecodeTokens)},
		// The minimum it decides on beside the mean it does not, so a
		// four-stream card that did not warn shows both numbers.
		{CodeShortStream, fmt.Sprintf("min_predicted_n %s over %d streams (mean %d), floor %d",
			orUnknown(countOrEmpty(s.Aggregate.MinPredictedN)), streamsSent(s), t.PredictedN, tape.MinDecodeTokens)},
		{CodeColdCache, fmt.Sprintf("cache label %q, %s maj faults/token",
			s.Cache.Label, formatFloat1(s.Memory.MajFaultsPerToken))},
		{CodeShortPromptForPrefill, fmt.Sprintf("%d prompt tokens, floor %d",
			PromptTokens(s), MinPrefillPromptTokens)},
		// The share behind cached_prefill, against the threshold the
		// sentence was decided on (cacheHitCached, TTP-88) — the same
		// threshold the round lines below print, so the run and its rounds
		// cannot disagree about where "cached" starts.
		{CodeCachedPrefill, cachedPrefillReading(s)},
		// The per-stream count beside the run-level flag it now decides
		// independently of (lead, 2026-09-15): the flag describes the means,
		// so both numbers are needed to answer "why did this card warn" — and
		// "why did it not" when the means agree and a stream does not.
		{CodeClientDisagrees, fmt.Sprintf("server %s, client %s, agrees %v, %d of %d streams disagree, tolerance %s",
			formatRate(t.PredictedPerSecond), formatRate(t.ClientPredictedPerSecond),
			t.ClientAgreesWithServer, s.Aggregate.DisagreeingStreams, answeredStreams(s),
			formatPct(tape.RateTolerance))},
		{CodeClientTimed, fmt.Sprintf("timings source %q, server %s, client %s",
			t.Source, formatRate(t.PredictedPerSecond), formatRate(t.ClientPredictedPerSecond))},
		{CodeTokensUncounted, fmt.Sprintf("predicted_n source %q, predicted_n %d",
			t.PredictedNSource, t.PredictedN)},
		// The reading is the three figures the predicate asks for, in its
		// order: the server's count, the client's own, and the TTFT that
		// witnesses a zero was measured rather than absent (TTP-177).
		{CodeTokensUnseen, fmt.Sprintf("predicted_n %d, tokens observed %d, ttft %s",
			t.PredictedN, t.TokensObserved, formatMs(t.TTFTMs))},
		{CodeThinkingIgnored, fmt.Sprintf("thinking requested %q, %d of %d streams opened a thinking block",
			s.Sampling.Thinking, s.Sampling.ThoughtAnyway, streamsSent(s))},
		// The stop marker is one of the tape's warnings and has its own row:
		// the two counts add up to the warnings the tape carries.
		{CodeRunInterrupted, fmt.Sprintf("%d of %d warning(s) are a stop marker", stopMarkers(s), len(s.Warnings))},
		{CodeRecorded, fmt.Sprintf("%d recorded warning(s)", len(s.Warnings)-stopMarkers(s))},
		{CodeMachineContended, fmt.Sprintf("contended %v, %d reason(s), loadavg1 %s",
			s.Contention.Contended, len(s.Contention.Reasons), formatFloat1(s.Contention.LoadAvg1))},
		{CodeConditionsChanged, explainConditions(s)},
		{CodeRunCutByClock, fmt.Sprintf("for %s, cut at %s, floor %d tokens",
			formatDuration(s.Limit.For), formatDuration(s.Limit.CutAt), s.Limit.MinTokens)},
		{CodeNoProcView, "rss at end " + formatGiB(s.Memory.AtEnd.RSSBytes)},
	}

	var b strings.Builder
	fmt.Fprintf(&b, "caveats of %s\n", orUnknown(s.ID))
	for _, r := range readings {
		verdict := "no "
		if c, ok := fired[r.code]; ok {
			verdict = strings.ToUpper(c.Severity[:1]) + c.Severity[1:]
		}
		fmt.Fprintf(&b, "  %-28s %-7s %s\n", r.code, verdict, r.reading)
	}
	// The figures the card qualifies, and which spelling it chose for each, so
	// a card that prints a bandwidth nobody expected says where it came from.
	fmt.Fprintf(&b, "  %-28s %s\n", "decode row", strings.Join(decodeParts(s), " · "))
	fmt.Fprintf(&b, "  %-28s %s\n", "prefill row", strings.Join(prefillParts(s, PromptTokens(s)), " · "))
	if parts := draftParts(s); len(parts) > 0 {
		fmt.Fprintf(&b, "  %-28s %s\n", "draft row", strings.Join(parts, " · "))
	}
	// Per round, which line of the Prompts row its prompt figures went to and
	// why (TTP-64, TTP-66, 2026-09-14): "why does round 3 have no prefill
	// figure" is answered by the same readRoundPrompt verdict the row used.
	// Every round, not the row's first eight: this is where a reader goes for
	// the rest.
	if s.Rounds > 1 && roundsCarryPrompt(s.PerRound) {
		pos := map[int]int{}
		word := "round "
		if IsChat(s) {
			word = "turn "
		}
		for _, p := range s.PerRound {
			pos[p.SpecNMax]++
			fmt.Fprintf(&b, "  %-28s %s\n", word+roundLabel(p, pos[p.SpecNMax]), explainRoundPrompt(p))
		}
	}
	if len(fired) == 0 {
		b.WriteString("  nothing qualifies this run's figures — every number on the card is quotable\n")
	}
	return b.String()
}

// placementContradictionReading is the placement_contradicted reading: the
// two figures the sentence names, and the source that made them checkable.
// An engine placement is never contradicted (bandwidth.Contradiction stands
// aside for the engine's own report), so its line says that rather than
// reading as a check that failed to run.
func placementContradictionReading(s *tape.RunSummary) string {
	if s.Placement.Source == placement.SourceEngine {
		return fmt.Sprintf("source %q — the engine's own report, not an estimate to check", s.Placement.Source)
	}
	if c := bandwidth.Contradiction(s); c != nil {
		return fmt.Sprintf("source %q: GPU%d placed %s, held %s",
			s.Placement.Source, c.Device, formatGiB(c.PlacedBytes), formatGiB(c.MeasuredBytes))
	}
	return fmt.Sprintf("source %q, no device the end reading contradicts", s.Placement.Source)
}

// bandwidthOverCeilingReading is the bandwidth_over_ceiling reading: the view
// that was refused, the figure it read, the bus or ceiling it exceeded, and
// the slack the rule allows — the four numbers behind the sentence, so a
// reader can restate the check (2026-09-16).
func bandwidthOverCeilingReading(s *tape.RunSummary) string {
	if r := bandwidth.RefusedFigure(s); r != nil {
		return fmt.Sprintf("%s figure %s, ceiling %s, slack %s",
			r.Which, formatGBs(r.BytesPerSec), formatGBs(r.LimitBytesPerSec), formatPct(bandwidth.CeilingSlack))
	}
	return "no bandwidth figure exceeds its ceiling"
}

// explainRoundPrompt is one round's reading for ExplainCaveats: the line of the
// Prompts row it went to, and the counts that decided it.
func explainRoundPrompt(p tape.RoundSummary) string {
	r := readRoundPrompt(p)
	switch {
	case r.cached:
		text := fmt.Sprintf("cache line: %d of %d cached (%s, cached from %s), %d evaluated",
			r.cachedN, r.prompt, formatPct(r.hitRatio), formatPct(tape.CachedHitRatio), r.evaluated)
		if r.rate > 0 {
			text += " at " + formatRateUnit(r.rate)
		}
		return text + "; no prefill figure for a cached tail"
	case r.rate <= 0 && r.prompt == 0:
		return "no prompt figures recorded"
	case r.rate <= 0:
		return fmt.Sprintf("no prefill figure: the server reported no prompt timings (%d evaluated per stream)",
			r.evaluated)
	case r.short:
		return fmt.Sprintf("no prefill figure: %d evaluated per stream, under the floor of %d",
			r.evaluated, MinPrefillPromptTokens)
	}
	return fmt.Sprintf("prefill line: %d evaluated per stream at %s, floor %d",
		r.evaluated, formatRateUnit(r.rate), MinPrefillPromptTokens)
}

// cachedPrefillReading is the cached_prefill reading: the recorded share
// against the threshold cacheHitCached decides on, so the listing shows the
// numbers behind the verdict rather than a second opinion.
func cachedPrefillReading(s *tape.RunSummary) string {
	hits, total := s.Cache.HitTokens, s.Cache.PromptTotal
	if total <= 0 {
		return "no prompt total recorded"
	}
	return fmt.Sprintf("cache %s hit (%d/%d), threshold %s",
		formatPct(float64(hits)/float64(total)), hits, total, formatPct(tape.CachedHitRatio))
}

// countOrEmpty is n, or "" when it was never recorded, for orUnknown.
func countOrEmpty(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprint(n)
}

// explainConditions is the conditions reading, or why there was none.
func explainConditions(s *tape.RunSummary) string {
	start, end := conditionEdges(s.Contention.Witnesses)
	switch {
	case len(s.Contention.Witnesses) == 0:
		return "no witnesses"
	case start == nil || end == nil:
		return fmt.Sprintf("%d witness(es), but not both edges", len(s.Contention.Witnesses))
	}
	clauses := conditionsClauses(s)
	if len(clauses) == 0 {
		return fmt.Sprintf("both edges read, nothing moved (cap %d → %d kHz, %s %s → %s °C)",
			start.CPUMaxKHz, end.CPUMaxKHz, orUnknown(start.TempSensor),
			formatFloat1(start.TempC), formatFloat1(end.TempC))
	}
	return strings.Join(clauses, " · ")
}
