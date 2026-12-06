package recorder

import (
	"context"
	"sync"
	"time"

	"github.com/midagedev/toktape/internal/server"
	"github.com/midagedev/toktape/internal/tape"
)

// What may end a run's generation, decided in one place (TTP-76, 2026-09-14).
//
// A run stops for one of three reasons — the model stopped (EOS), the token
// cap was reached, or the clock ran out — and which of them is allowed depends
// on what the user named. That decision is a five-row table, and a table
// resolved in three places is three places to get a row wrong, so it is
// resolved exactly once, in Options.limit, and carried from there as data: the
// recorder reads tape.LimitSummary and the tape records it verbatim.
//
// The clock exists because a token count is the wrong unit for "how long".
// The same 256 tokens is 1.8 s on one box and two minutes on another, and the
// thing a first run is aimed at — a clip somebody will watch, a card that
// settles an argument — is measured in seconds. See DefaultFor.

const (
	// DefaultFor is the wall-clock budget a run gets when nobody named one.
	//
	// The arithmetic that chose it is also the argument that a token count
	// cannot be the default on this axis. 256 tokens is 1.8 s at 140 tok/s (a
	// 7B on a 3090), 19 s at 13.5 tok/s (this repo's own hero rig) and 128 s
	// at 2 tok/s (a large model with no GPU): one number is a blink at one end
	// of that range and a wait at the other. Twenty seconds of wall clock over
	// the same three machines gives roughly 2800, 270 and 40 tokens — every
	// one of them above tape.MinDecodeTokens, so every one of them is a decode
	// rate and not a sample. It is also a clip a reader sits through: a 20 s
	// run is a 25 s clip, 31 s with --open.
	//
	// It is not sized to contain a reasoning model's thought, and it will not
	// be (TTP-139, 2026-09-20). An R1-class model thinks three to eight
	// thousand tokens, so a default run against one ends mid-thought and the
	// card says so — "2800 out · 2800 thinking" beside an answer-cut caveat
	// that names --for. That reads like a defect and is not one: what a
	// default run measures is a decode rate, and a reasoning model's tokens
	// are decode tokens at that rate — the server counts reasoning_content in
	// predicted_n exactly like an answer token (tape.TokenRecord.Reasoning).
	// The rate is the same measurement whether the model thought or answered.
	// An answer in the transcript is a nicer artifact, not a better figure.
	//
	// Two ways of buying that artifact were rejected, and are recorded here
	// so the next reader meets the argument at the constant:
	//
	//   - Raise this. Every non-reasoning run — the majority — pays a two to
	//     three times longer default and clip for a benefit it does not get,
	//     and no number delivers the guarantee anyway: 60 s holds a 3k
	//     thought at 140 tok/s and holds nothing at 40. A fixed time cannot
	//     contain a variable-length thought on a variable-speed box, which is
	//     the same mismatch the paragraph above uses against a token count.
	//   - Raise it only for a reasoning model. That needs a length nobody
	//     observed and a tape field saying the budget was defaulted, which is
	//     the shape this project rejected the same day.
	//
	// A reader who wants the answer asks for it: --for buys wall clock and
	// --think-budget caps the thinking, and answerCutWarning names them.
	DefaultFor = 20 * time.Second
	// DefaultMaxTokens is the per-stream cap a request carries when the user
	// named none. It is a runaway guard, not a target: what ends a default run
	// is the clock, and this is what is left if the clock ever fails to.
	//
	// Sending nothing is not the alternative. llama-server with no n_predict
	// generates until the context is full, so a run whose clock failed would
	// then have nothing behind it at all — which is why
	// tape.LimitSummary.MaxTokens is documented as always sent.
	//
	// It is sized so that the sentence above can be true (TTP-145, 2026-09-20).
	// At 2048 it was not: the guard fires before the clock on any box past
	// 2048/20 = 102 tok/s per stream, so on most machines the cap was the
	// terminator and every sentence this tool writes about the clock being
	// the default's budget was false for that reader. The arithmetic was
	// already written down two constants above — DefaultFor's own worked
	// example computes 2800 tokens for twenty seconds on a 7B at 140 tok/s —
	// and 2800 > 2048 went unnoticed.
	//
	// guardRate is the per-stream decode rate above which the guard would
	// start terminating default runs again, and it is deliberately far past
	// anything DefaultFor's example cites: a small model on current hardware
	// can pass 140 by a wide margin, and a guard that has to be re-argued
	// every time somebody buys a GPU is not a guard.
	//
	// The slow-box cost is real and is accepted: if the clock fails on a 2
	// tok/s box this is now 66 minutes rather than 17. That is a choice
	// between two failures of a mechanism that is not supposed to fire at
	// all, and the one that happens every day is worse than the one that
	// needs the clock to break first.
	DefaultMaxTokens = int(DefaultFor/time.Second) * guardRate
	// guardRate is DefaultMaxTokens' divisor, named so the relationship
	// cannot drift: the guard is the clock's length times a decode rate no
	// stream is expected to reach.
	guardRate = 400
	// NoClock is the Options.For value that means "this run has no wall-clock
	// budget"; it is what `--for 0` sets. Zero cannot mean it, because zero is
	// the zero value and the zero value has to be the sane default. Same shape
	// as NoWait, for the same reason.
	NoClock = -1 * time.Nanosecond
	// floorPoll is how often the clock re-asks whether the streams it wants to
	// cut have reached the floor. It is short next to a decode step on any
	// machine, so the cut lands within a token of the moment it becomes legal.
	floorPoll = 10 * time.Millisecond
	// openAICutGraceShare is the share of For the clock may hold its cut
	// back on a ServerOpenAI run, waiting for the live streams to end on
	// their own (TTP-170, 2026-09-21). On that one kind a cut destroys the
	// whole measurement — the server counts tokens only in a closing usage
	// message, and a cancelled stream never gets one — so where the floor
	// already holds the cut back to keep a measurement VALID, the grace
	// holds it back to keep the measurement AT ALL. Half the clock again is
	// sized against the day it was measured: the six overrun caps needed up
	// to 4.4 s past a 20 s clock (0.22 x For), and half covers that class
	// with margin while keeping the bound honest — a 20 s ask can become at
	// most 30 s, so a pathological server cannot hang the run. Every other
	// kind gets no grace at all: on llama.cpp a cut stream still reports its
	// timings, the same cut costs nothing, and the clock's behaviour is
	// byte-identical to before this existed.
	openAICutGraceShare = 0.5
)

// limit resolves the five rows of the table `--help` prints, once per run.
//
//	given                | what ends the generation
//	---------------------|-------------------------------------------------
//	neither              | the clock at DefaultFor, DefaultMaxTokens, or EOS
//	--for D only         | the clock at D, DefaultMaxTokens, or EOS
//	--n-predict N only   | the cap at N, or EOS. No clock.
//	both                 | whichever comes first
//	--for 0              | no clock
//
// The third row is the one with a reason behind it: naming a token count is an
// explicit choice about how long the run should be, and a default that then
// cut the run short would be overruling the user on the axis they just spoke
// on. It is also what keeps a command somebody recorded a card with — this
// repo's own hero is `--n-predict 240` — behaving exactly as it was recorded.
//
// MinTokens is the floor, and it is in force whenever there is a clock at all:
// a budget that lands a stream under tape.MinDecodeTokens produces the "sample"
// first run the budget exists to prevent.
func (o Options) limit() tape.LimitSummary {
	// Named is decided before the defaults are applied: afterwards a cap the
	// user gave and the runaway guard are indistinguishable, and the tape has
	// to be able to tell them apart to reproduce the "both" row.
	out := tape.LimitSummary{For: o.For, MaxTokens: o.MaxTokens, MaxTokensNamed: o.MaxTokens > 0}
	switch {
	case out.For < 0: // NoClock: the user said no clock, and that is a choice
		out.For = 0
	case out.For == 0 && out.MaxTokens <= 0: // neither: the default budget
		out.For = DefaultFor
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = DefaultMaxTokens
	}
	if out.For > 0 {
		out.MinTokens = tape.MinCutTokens
	}
	return out
}

// chatLimit is the table's answer for a chat session (`toktape chat`,
// 2026-09-24), and the reason it is not a sixth row of limit: a chat has no
// clock at all, whatever was typed. The clock exists to make a run the length
// of a clip; a person reading an answer is not a clip, and a budget that cut
// the third turn of a conversation mid-sentence would be the tool overruling
// the only reader there is. So For is 0 and MinTokens is 0 — NoClock's row —
// and Open refuses a For > 0 rather than dropping it silently.
//
// The cap is the user's own when they named one, and otherwise 0 here: there
// is no single cap on a chat tape, because each turn is capped by the room
// the conversation has left in the slot (Session.answerCap), and that room
// shrinks turn by turn. Every record carries the cap its turn was sent with
// in PromptRecord.MaxTokens. DefaultMaxTokens is deliberately absent: it is
// a runaway guard sized against DefaultFor's clock, and a chat answer that
// stopped at 8000 tokens because a benchmark default said so would be an
// answer cut for a reason that does not apply to it.
func (o Options) chatLimit() tape.LimitSummary {
	out := tape.LimitSummary{MaxTokensNamed: o.MaxTokens > 0}
	if o.MaxTokens > 0 {
		out.MaxTokens = o.MaxTokens
	}
	return out
}

// limitOf is the run's limit as the tape records it: what was asked for,
// when the clock actually cut, and what the streams' own finish words say
// ended them (TTP-135). They are one struct because a reader needs the whole
// of it to say anything — a CutAt without a For is unreadable, a For without
// a CutAt is a budget nothing spent, and a CappedStreams without an
// EndingsObserved beside it cannot tell an observed none from a tape that
// cannot say.
//
// The endings are counted here, from the records, because the finish word
// has been in every tape since PromptRecord existed and the summary is all a
// renderer reads. Which case a record is in is not decided here (lead,
// 2026-09-19): PromptRecord.EndedOnCap and EndedOnContextExhaustion own that,
// because the transcript labels the same records one at a time and a
// predicate authored in two packages is how the ragged clause ended up with
// two renderers saying opposite things about one run. The two counts are
// disjoint and the streams that finished on their own complete
// EndingsObserved. A failed stream is not an answered one and counts toward
// neither; a cut stream carries no word (the server never said one) and so
// counts toward neither as well.
func limitOf(asked tape.LimitSummary, cutAt time.Duration, recs []tape.RequestRecord) tape.LimitSummary {
	asked.CutAt = cutAt
	for i := range recs {
		r := &recs[i]
		if r.Error != "" || r.Prompt.FinishReason == "" {
			continue
		}
		asked.EndingsObserved++
		switch {
		case r.Prompt.EndedOnContextExhaustion():
			asked.ContextExhaustedStreams++
		case r.Prompt.EndedOnCap():
			asked.CappedStreams++
		}
	}
	return asked
}

// clock is a run's wall-clock budget: the one thing that ends a generation
// early, and the only owner of that decision.
//
// It cancels a context derived from the caller's, so a cut is indistinguishable
// from a cancellation down in internal/server — which is the point: the stream
// loop needs no case for it. Telling the two apart is done here, by the
// snapshot of who was still live at the instant of the cut.
//
// The floor can make the run longer than the budget, and on a slow box it will:
// the cut waits until every live stream has tape.MinCutTokens or has ended on
// its own. It can in principle wait indefinitely, on a server that has accepted
// a request and generates nothing — but that is the package's existing
// contract ("the only deadline is ctx", internal/server Client.Stream), not a
// new hazard, and the caller's own context is still the way out of it.
//
// The grace (TTP-170, 2026-09-21) is a second, bounded hold with a different
// job: on a ServerOpenAI run — the kind whose streams report nothing without
// a closing usage message — the cut does not shorten the measurement, it
// destroys it, so within openAICutGraceShare x For of the budget the cut also
// waits for the live streams to end on their own. Unlike the floor it is
// bounded: when the allowance runs out the cut fires exactly as it always
// did. The allowance is recorded on LimitSummary.Grace as it is armed, so a
// reader tells a run that went long on purpose from one whose floor held it.
type clock struct {
	cancel  context.CancelFunc
	stopped chan struct{} // closed by stop
	exited  chan struct{} // closed by the goroutine

	mu    sync.Mutex
	cutAt time.Duration
	live  []bool
}

// startClock derives the context the streams run under and starts the budget
// against origin, which is the instant the first request goes out.
//
// The origin is the send and not the first token deliberately. A clip replays
// the run at 1:1, so the number that makes a clip's length predictable is
// measured from the same place the clip starts; and under concurrency the time
// to the first token is queue wait plus prefill, which can be seconds. That
// those seconds are inside the budget is exactly why the floor exists.
//
// With no budget it returns ctx unchanged and a clock that never fires, so the
// caller has no second code path.
func (r *run) startClock(ctx context.Context, st *state, origin time.Time) (context.Context, *clock) {
	c := &clock{stopped: make(chan struct{}), exited: make(chan struct{})}
	if r.limit.For <= 0 {
		close(c.exited)
		return ctx, c
	}
	cctx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	min := r.limit.MinTokens
	// The grace is armed before the goroutine starts so the allowance is on
	// the limit whatever the clock then does with it: Grace records what
	// WAS allowed, and CutAt — read against For — says whether any of it
	// was spent. It exists only on the kind whose cut destroys the
	// measurement; arming it changes nothing about when the cut fires on
	// any other kind.
	grace := time.Duration(0)
	if r.kind == tape.ServerOpenAI {
		grace = time.Duration(openAICutGraceShare * float64(r.limit.For))
		r.limit.Grace = grace
	}
	go func() {
		defer close(c.exited)
		timer := time.NewTimer(r.limit.For)
		defer timer.Stop()
		select {
		case <-c.stopped:
			return
		case <-cctx.Done():
			return
		case <-timer.C:
		}
		// The budget is up. The floor decides when the cut is legal, the
		// grace whether cutting now buys anything, and they compose into one
		// wait: the cut lands on the first poll at which the floor is
		// satisfied AND (no grace remains OR nothing is live any more). With
		// no grace that is the floor alone — today's behaviour, byte for
		// byte; with a grace and nothing live (every stream already ended on
		// its own) it breaks at once, so the common capped run is not held.
		live := func() bool {
			for _, on := range st.cutSnapshot() {
				if on {
					return true
				}
			}
			return false
		}
		deadline := time.Now().Add(grace)
		tick := time.NewTicker(floorPoll)
		defer tick.Stop()
		for {
			if st.atFloor(min) && (grace <= 0 || !live() || !time.Now().Before(deadline)) {
				break
			}
			select {
			case <-c.stopped:
				return
			case <-cctx.Done():
				return
			case <-tick.C:
			}
		}
		// The snapshot and the cancel are one decision: state takes it under
		// the same mutex OnEnd takes, so a stream that ends from here on was
		// ended by this cancel and a stream that had already ended is not in
		// the snapshot.
		c.mu.Lock()
		c.live, c.cutAt = st.cutSnapshot(), time.Since(origin)
		c.mu.Unlock()
		cancel()
	}()
	return cctx, c
}

// cut reports when the clock fired and which streams were still live then.
// cutAt is 0 until it fires, and never changes afterwards.
func (c *clock) cut() (time.Duration, []bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cutAt, c.live
}

// stop ends the budget. It is called once, after the streams are done, and
// releases the derived context whether the clock fired or not.
func (c *clock) stop() {
	close(c.stopped)
	<-c.exited
	if c.cancel != nil {
		c.cancel()
	}
}

// markCut turns the streams the clock ended into records of a cut, and reports
// how many it marked.
//
// A cut stream is not a failed one. Its tokens arrived, and its timings are
// the server's own up to the last chunk received — internal/server/sse.go
// documents that they ride every chunk under timings_per_token, which both
// request paths set — so the rate over it is a measurement. The only thing
// missing is the final chunk, which is precisely what tape.PromptRecord.Cut
// says. FinishReason is left empty because the server never said a word, and
// the read loop's "context canceled" is cleared: an Error here makes every
// renderer, and tape.AggregateTimings.StreamsFailed, read a cut run as a
// broken one.
//
// live[i] was taken the instant before the cancel, so a stream can have reached
// its own finish chunk in between. One that did carries a FinishReason and is
// left alone: the server's word outranks our snapshot.
//
// The same instant lets a stream fail on its own: its connection dropped or an
// error event arrived just before the cancel, and it is still in the snapshot.
// Clearing that Error would put a real failure ("the server may have crashed")
// into a tape that says the budget ended the stream, so only a stream whose
// Error is the cancel (cancelOrClean, the rule markStopped applies) is marked;
// any other keeps its Error and its place among the failed streams
// (recgap3, 2026-12-06).
func markCut(recs []tape.RequestRecord, live []bool) int {
	n := 0
	for i := range recs {
		if i >= len(live) || !live[i] {
			continue
		}
		if recs[i].Prompt.FinishReason != "" {
			keepFinished(&recs[i])
			continue
		}
		if !cancelOrClean(&recs[i]) {
			continue
		}
		recs[i].Prompt.Cut = true
		recs[i].Error = ""
		n++
	}
	return n
}

// cancelOrClean says whether a stream's Error, if it has one, is the cancel the
// stop or the clock made rather than a failure of the stream's own: no Error, or
// the one spelling of a cancel internal/server writes for every stream the
// client cancelled (server.CancelledPrefix, "server: the stream was cancelled
// after 3 tokens: context canceled", or "... before a token arrived: ..." when
// no token had). It is the one rule markCut, markStopped and keepFinished share
// (recgap3, 2026-12-06): a stream that carries anything else failed before the
// cancel reached it, and the run is judged on that.
func cancelOrClean(r *tape.RequestRecord) bool {
	return r.Error == "" || server.IsCancelled(r.Error)
}

// keepFinished clears the Error of a stream that has the server's finish word
// and no failure but the cancel that came after it (recgap, 2026-12-06). The
// finish chunk is the answer; what a cancel between it and "[DONE]" costs is
// the closing usage and timings, and reading it as a failed stream threw the
// answer away — a single-stream run said "before a stream answered" and wrote
// no tape. The word is the server's own, so the stream is whole: it is not
// marked cut, and it is not counted among the streams the stop or the clock
// ended. A stream that failed in any other way after its finish word (the
// connection dropped, an error event) keeps its Error.
func keepFinished(r *tape.RequestRecord) {
	if r.Prompt.FinishReason != "" && server.IsCancelled(r.Error) {
		r.Error = ""
	}
}

// allFailed reports whether no record is usable: every stream carries an error.
// A run with one answered stream out of four is evidence and is not a failure
// (internal/server RunConcurrent), and after markCut a cut stream is answered.
func allFailed(recs []tape.RequestRecord) bool {
	for i := range recs {
		if recs[i].Error == "" {
			return false
		}
	}
	return true
}
