package render

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/midagedev/toktape/internal/tape"
	"github.com/midagedev/toktape/internal/tui"
)

// TestSoundtrackIsDeterministic: two renders of one tape are the same samples.
// Blocks a wall-clock read or a map iteration leaking into the mix.
func TestSoundtrackIsDeterministic(t *testing.T) {
	tp := tui.ExampleTape()
	opts := Options{PrefillLead: time.Second}
	a, err := Soundtrack(tp, opts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Soundtrack(tp, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a, b) {
		t.Fatalf("two soundtracks differ (%d and %d samples)", len(a), len(b))
	}
	if len(a) == 0 {
		t.Fatal("the soundtrack is empty")
	}
}

// TestSoundtrackLengthIsTheClip: the audio is exactly Count frames of 1/FPS,
// stereo. Blocks a soundtrack that drifts from the picture — a sample count
// taken from Duration (the last frame's timestamp) rather than from the
// frames ffmpeg will hold, or from a schedule built with different options.
func TestSoundtrackLengthIsTheClip(t *testing.T) {
	tp := tui.ExampleTape()
	lead := FirstToken(tp) / 2
	if lead <= 0 {
		t.Fatal("the example tape has no first token to open before")
	}
	sets := []Options{
		{},
		{Duration: 3 * time.Second},
		{NoPoster: true},
		{ColdOpen: true},
		{PrefillLead: lead},
	}
	for _, opts := range sets {
		_, sched, err := prepare(tp, opts.withVideoDefaults())
		if err != nil {
			t.Fatal(err)
		}
		samples, err := Soundtrack(tp, opts)
		if err != nil {
			t.Fatal(err)
		}
		want := 2 * sched.Count * SampleRate / sched.FPS
		if len(samples) != want {
			t.Errorf("options %+v: %d samples, want %d (count %d, fps %d)",
				opts, len(samples), want, sched.Count, sched.FPS)
		}
	}
}

// TestSoundtrackSilentBeforeTheFirstSend: nothing is heard before the first
// request is sent — the poster, the intro, and the whole cold open. Blocks a
// thock or a hum placed on the wrong phase, which is what the prototype's
// subtraction did once the schedule stopped being 1:1, and what a clock that
// ignored the poster would do on every clip.
func TestSoundtrackSilentBeforeTheFirstSend(t *testing.T) {
	tp := tui.ExampleTape()
	for _, opts := range []Options{{}, {NoPoster: true}, {ColdOpen: true}} {
		samples, err := Soundtrack(tp, opts)
		if err != nil {
			t.Fatal(err)
		}
		_, sched, err := prepare(tp, opts.withVideoDefaults())
		if err != nil {
			t.Fatal(err)
		}
		first := tp.Requests[0].StartedAt
		for _, req := range tp.Requests[1:] {
			if req.StartedAt < first {
				first = req.StartedAt
			}
		}
		clip, ok := sched.ClipOf(first)
		if !ok {
			t.Fatalf("options %+v: the first send at %v is not in the clip", opts, first)
		}
		// A millisecond short of the send, so the thock's first sample — which
		// is the send — is not required to be silent.
		until := clip - time.Millisecond
		n := int(until.Seconds() * SampleRate)
		if n > len(samples)/2 {
			n = len(samples) / 2
		}
		for i := 0; i < n; i++ {
			if samples[i*2] != 0 || samples[i*2+1] != 0 {
				t.Fatalf("options %+v: sample %d (%.3fs) is %d/%d, before the first send at %.3fs",
					opts, i, float64(i)/SampleRate, samples[i*2], samples[i*2+1], clip.Seconds())
			}
		}
		if n < SampleRate/10 {
			t.Fatalf("options %+v: only %d silent samples before the send; the lead-in was not tested", opts, n)
		}
	}
}

// TestSoundtrackAdapts: a slow stream is ticks you can count, a fast one is a
// texture that does not drop out. Blocks losing the crossfade — every token a
// tick at 150 tok/s, or a wash with holes at 6.
func TestSoundtrackAdapts(t *testing.T) {
	const (
		span = 6 * time.Second
		slow = 6.0
		fast = 150.0
		mid  = 4 * time.Second
	)
	slowTape := rateTape(slow, span)
	fastTape := rateTape(fast, span)

	slowPCM, err := Soundtrack(slowTape, Options{})
	if err != nil {
		t.Fatal(err)
	}
	fastPCM, err := Soundtrack(fastTape, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for name, pcm := range map[string][]int16{"slow": slowPCM, "fast": fastPCM} {
		if err := peakWithin(pcm); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	_, slowSched, err := prepare(slowTape, Options{}.withVideoDefaults())
	if err != nil {
		t.Fatal(err)
	}
	lo, hi, nTok := middleTokenSpan(t, slowTape, slowSched, mid)
	bursts := countBursts(rmsFrames(slowPCM, lo, hi, 5*time.Millisecond, time.Millisecond), time.Millisecond)
	// ±15%. The ticks are one envelope hump each; a wash, or ticks that
	// merged, lands outside it.
	loN := int(math.Round(float64(nTok) * 0.85))
	hiN := int(math.Round(float64(nTok) * 1.15))
	if bursts < loN || bursts > hiN {
		t.Errorf("slow: %d bursts in the middle %s, want within 15%% of %d tokens [%d, %d]",
			bursts, mid, nTok, loN, hiN)
	}

	_, fastSched, err := prepare(fastTape, Options{}.withVideoDefaults())
	if err != nil {
		t.Fatal(err)
	}
	flo, fhi, _ := middleTokenSpan(t, fastTape, fastSched, mid)
	env := rmsFrames(fastPCM, flo, fhi, 30*time.Millisecond, 10*time.Millisecond)
	const floor = -40.0
	for i, rms := range env {
		db := dBFS(rms)
		if math.IsNaN(db) || math.IsInf(db, 0) || db < floor {
			t.Fatalf("fast: 30ms window %d is %.1f dBFS, want none below %.0f", i, db, floor)
		}
	}
}

// rateTape is one stream of evenly spaced tokens over span, the smallest tape
// a rate can be heard on. The first token is at the send, so there is no
// prefill hum under the ticks.
func rateTape(tokPerSec float64, span time.Duration) *tape.Tape {
	n := int(math.Round(tokPerSec * span.Seconds()))
	if n < 2 {
		n = 2
	}
	step := time.Duration(float64(time.Second) / tokPerSec)
	req := tape.RequestRecord{Index: 0, Slot: 0}
	for i := 0; i < n; i++ {
		req.Tokens = append(req.Tokens, tape.TokenEvent{T: time.Duration(i) * step, Index: i})
	}
	return &tape.Tape{Schema: tape.SchemaVersion, Requests: []tape.RequestRecord{req}}
}

// middleTokenSpan is the central `mid` of the token run, in clip time, and
// how many tokens fall in it.
func middleTokenSpan(t *testing.T, tp *tape.Tape, sched Schedule, mid time.Duration) (lo, hi time.Duration, n int) {
	t.Helper()
	var clips []time.Duration
	for _, req := range tp.Requests {
		for _, tok := range req.Tokens {
			c, ok := sched.ClipOf(req.StartedAt + tok.T)
			if ok {
				clips = append(clips, c)
			}
		}
	}
	if len(clips) < 2 {
		t.Fatal("the tape has fewer than two tokens in the clip")
	}
	span := clips[len(clips)-1] - clips[0]
	if span <= mid {
		t.Fatalf("token span %v is not longer than the %v window", span, mid)
	}
	margin := (span - mid) / 2
	lo, hi = clips[0]+margin, clips[len(clips)-1]-margin
	for _, c := range clips {
		if c >= lo && c <= hi {
			n++
		}
	}
	if n == 0 {
		t.Fatal("no tokens in the middle window")
	}
	return lo, hi, n
}

// rmsFrames is the RMS of each window of win starting inside [lo, hi), hopped
// by hop. Full scale is the int16 peak the master normalises against.
func rmsFrames(pcm []int16, lo, hi, win, hop time.Duration) []float64 {
	n := len(pcm) / 2
	i0 := int(lo.Seconds() * SampleRate)
	i1 := int(hi.Seconds() * SampleRate)
	w := int(win.Seconds() * SampleRate)
	h := int(hop.Seconds() * SampleRate)
	if w < 1 || h < 1 || i0 < 0 {
		return nil
	}
	var out []float64
	for s := i0; s+w <= i1 && s+w <= n; s += h {
		var acc float64
		for i := 0; i < w; i++ {
			l := float64(pcm[(s+i)*2]) / 32767
			r := float64(pcm[(s+i)*2+1]) / 32767
			acc += l*l + r*r
		}
		out = append(out, math.Sqrt(acc/float64(2*w)))
	}
	return out
}

// countBursts counts separate rises of a 5 ms RMS envelope whose samples are
// hop apart. The threshold sits part-way from the bed (the 20th percentile:
// the gap between ticks, including while a chime decays under the first of
// them) to the peaks.
//
// A tick's own voice is 40 ms and its envelope can cross that threshold more
// than once — the partials beat. Crossings closer than the voice are one
// burst. At 6 tok/s the gaps between tokens are ~167 ms, so the two do not
// meet. A NaN in the envelope is not a burst count; -1 fails the caller.
func countBursts(env []float64, hop time.Duration) int {
	if len(env) == 0 {
		return 0
	}
	sorted := slices.Clone(env)
	slices.Sort(sorted)
	floor := sorted[len(sorted)/5]
	peak := sorted[len(sorted)*99/100]
	thresh := floor + 0.35*(peak-floor)
	// How long the envelope must stay under the threshold before the next rise
	// is a new burst. Shorter than the 40 ms tick voice, longer than the
	// partials' ripple, shorter than the gap between tokens.
	hang := int((40 * time.Millisecond) / hop)
	if hang < 1 {
		hang = 1
	}
	bursts := 0
	below := hang // start "already separated", so a rise at sample 0 counts
	for _, v := range env {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return -1
		}
		if v >= thresh {
			if below >= hang {
				bursts++
			}
			below = 0
			continue
		}
		below++
	}
	return bursts
}

func dBFS(rms float64) float64 {
	if rms <= 0 {
		return math.Inf(-1)
	}
	return 20 * math.Log10(rms)
}

// peakWithin rejects a peak above -1 dBFS by more than one LSB. The master
// aims the peak at exactly -1 dBFS; rounding to int16 is the one LSB. A NaN
// in the mix survives the conversion as an extreme sample and fails the same
// ceiling.
func peakWithin(pcm []int16) error {
	const full = 32767.0
	ceiling := full*math.Pow(10, -1.0/20) + 1
	var peak float64
	for _, s := range pcm {
		a := math.Abs(float64(s))
		if math.IsNaN(a) || math.IsInf(a, 0) || a > peak {
			peak = a
		}
	}
	if math.IsNaN(peak) || math.IsInf(peak, 0) || peak > ceiling {
		return fmt.Errorf("peak %v above -1 dBFS + 1 LSB (ceiling %v)", peak, ceiling)
	}
	return nil
}
