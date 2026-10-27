package render

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sort"
	"time"

	"github.com/midagedev/toktape/internal/tape"
)

// SampleRate is the soundtrack's sample rate. 48 kHz is the rate AAC in an
// mp4 is expected to carry, and it divides the 30 fps frame grid (1600
// samples a frame), so a clip of Count frames is an integer number of samples
// with nothing left over to drift against the picture.
const SampleRate = 48000

// Variant "a" of the listening prototype (scratch/sfx/synth): the minimal
// soundtrack. These are the numbers a listening pass settled; they are not
// tuned here. Amplitudes are linear, before the master soft clip and the
// peak normalisation to -1 dBFS.
//
// The crossfade is the whole of the adaptive behaviour. sndTickRate and below,
// each token is a tick and a stream can be counted by ear; sndFlowRate and
// above, the ticks have dissolved into grains and a band-passed flow. Between
// the two, smoothstep on the log of the rate. The rate is a leaky integrator
// over token arrivals with time constant sndRateTau, and once the card is up
// the run is over, so it lets go with sndRateRelease instead of ringing the
// flow on through the hold.
const (
	sndTickAmp  = 0.22
	sndFlowAmp  = 0.22
	sndGrainAmp = 0.10
	sndHumAmp   = 0.035
	sndChimeAmp = 0.16
	sndCardAmp  = 0.22
	sndSendAmp  = 0.18

	sndTickRate    = 12.0
	sndFlowRate    = 60.0
	sndRateTau     = 0.4
	sndRateRelease = 0.12
)

const sndTwoPi = 2 * math.Pi

// Soundtrack renders the tape's soundtrack: interleaved stereo int16
// (L, R, L, R, …) at SampleRate, one sample per channel for each of the
// clip's frames (len == 2 * Count * SampleRate / FPS).
//
// It is a pure function of the tape and the options, on the same schedule
// Frames uses, so the same tape rendered twice is the same samples and the
// audio ends when the video does. Events are placed with Schedule.ClipOf and
// the card begins at Schedule.CardClip; this file does not re-derive either
// clock. The cold open and the poster frame stay silent because neither is a
// run instant: ClipOf never maps one onto them.
func Soundtrack(tp *tape.Tape, opts Options) ([]int16, error) {
	if tp == nil {
		return nil, fmt.Errorf("render: soundtrack: no tape")
	}
	_, sched, err := prepare(tp, opts.withVideoDefaults())
	if err != nil {
		return nil, err
	}
	if sched.FPS <= 0 || sched.Count <= 0 {
		return nil, fmt.Errorf("render: soundtrack: the schedule has no frames")
	}

	// Count/FPS, not Duration. Duration is the last frame's timestamp; the
	// video holds that frame for one more frame time, and ffmpeg's picture is
	// Count frames of 1/FPS. The sample count is the integer form of the same
	// length (at 30 fps and 48 kHz it is exact).
	total := float64(sched.Count) / float64(sched.FPS)
	n := int(int64(sched.Count) * SampleRate / int64(sched.FPS))
	m := &mix{l: make([]float64, n), r: make([]float64, n)}

	// clipEpoch puts back the third of a nanosecond posterFrame truncates, so
	// int(t*SampleRate) is the sample the frame holds. See Schedule.clipEpoch.
	epoch := sched.clipEpoch()
	clipOf := func(run time.Duration) (float64, bool) {
		d, ok := sched.ClipOf(run)
		if !ok {
			return 0, false
		}
		return d.Seconds() + epoch, true
	}
	cardStart := sched.CardClip().Seconds() + epoch
	// Where the streaming phase opens. A send the window cut off still hums
	// from here, which is the first instant of that stream the clip shows.
	streamStart, _ := clipOf(sched.RunFrom)

	nStreams := len(tp.Requests)
	panOf := func(i int) float64 {
		if nStreams <= 1 {
			return 0
		}
		return -0.55 + 1.1*float64(i)/float64(nStreams-1)
	}

	// The aggregate rate on a 1 ms grid of clip time: a leaky integrator, so
	// one token does not flip the mix and a stall drains it.
	const grid = 1000
	nGrid := int(total*grid) + 1
	counts := make([]float64, nGrid)
	for _, req := range tp.Requests {
		for _, tok := range req.Tokens {
			if c, ok := clipOf(req.StartedAt + tok.T); ok && c < total {
				counts[int(c*float64(grid))]++
			}
		}
	}
	rate := make([]float64, nGrid)
	{
		r := 0.0
		for i := range counts {
			inst := counts[i] * grid
			r += (inst - r) * (1.0 / grid) / sndRateTau
			if float64(i)/grid >= cardStart {
				r *= math.Exp(-1.0 / grid / sndRateRelease)
			}
			rate[i] = r
		}
	}
	rateAt := func(c float64) float64 {
		i := int(c * grid)
		if i < 0 || i >= nGrid {
			return 0
		}
		return rate[i]
	}

	// 1. Each request's send: a soft key thock.
	for i, req := range tp.Requests {
		if c, ok := clipOf(req.StartedAt); ok {
			m.add(c, .08, sndSendAmp, panOf(i), func(t float64) float64 {
				return sndSine(420*math.Exp(-t*18), t)*math.Exp(-t/0.018) + 0.3*sndSine(1900, t)*math.Exp(-t/0.004)
			})
		}
	}

	// 2. Prefill: a breathing hum from send to first token, on the spinner's
	// 800 ms period, its pitch lifting with prompt progress. The progress
	// fraction is a step function of clip time, built once per stream. The
	// value at a sample is the one the per-sample scan used to compute — the
	// last progress row at or before that sample, in the tape's order — so
	// the hum does not re-walk the rows 48 000 times a second.
	for i, req := range tp.Requests {
		if len(req.Tokens) == 0 {
			continue
		}
		s, ok1 := clipOf(req.StartedAt)
		if !ok1 {
			s = streamStart
		}
		e, ok2 := clipOf(req.StartedAt + req.Tokens[0].T)
		if !ok2 || e-s < 0.2 {
			continue
		}
		steps := progressSteps(req, clipOf)
		phase := 0.0
		dur := e - s
		amp := sndHumAmp / math.Sqrt(float64(nStreams))
		m.add(s, dur+0.15, amp, panOf(i)*0.5, func(t float64) float64 {
			f0 := 196 * (1 + 0.06*fracAt(steps, s+t))
			phase += sndTwoPi * f0 / SampleRate
			env := math.Min(1, t/0.35) * math.Min(1, math.Max(0, (dur+0.15-t)/0.15))
			breath := 0.65 + 0.35*math.Cos(sndTwoPi*t/0.8)
			return env * breath * (math.Sin(phase) + 0.5*math.Sin(1.5*phase) + 0.15*math.Sin(3*phase))
		})
	}

	// 3. First token of each stream: a chime, a pentatonic step per stream.
	penta := []float64{659.25, 783.99, 880.00, 1046.50, 1174.66, 1318.51, 1567.98, 1760.0}
	for i, req := range tp.Requests {
		if len(req.Tokens) == 0 {
			continue
		}
		if c, ok := clipOf(req.StartedAt + req.Tokens[0].T); ok {
			f := penta[i%len(penta)]
			m.add(c, 2.2, sndChimeAmp/math.Sqrt(float64(max(1, nStreams))), panOf(i), sndChime(f, 1.1))
		}
	}

	// 4. Tokens: ticks fading into grains as the rate rises. Reasoning tokens
	// are lower and duller than answer tokens. A token that falls on the card
	// is not played — the card has its own chord, and a tick on top of it
	// reads as the run still going.
	for i, req := range tp.Requests {
		for _, tok := range req.Tokens {
			c, ok := clipOf(req.StartedAt + tok.T)
			if !ok || c >= cardStart {
				continue
			}
			r := rateAt(c)
			x := flowMix(r)
			j := hash01(tok.Index*131 + i*7919)
			f := 2300 * (1 + 0.08*(j-0.5)) * (1 + 0.04*float64(i))
			dec := 0.006
			if tok.Reasoning {
				f *= 0.62
				dec = 0.009
			}
			if ta := sndTickAmp * (1 - x) / math.Sqrt(math.Max(1, r/6)); ta > 1e-4 {
				ff, fd := f, dec
				m.add(c, 0.04, ta, panOf(i), func(t float64) float64 {
					return sndSine(ff, t)*math.Exp(-t/fd) + 0.35*sndSine(ff*2.76, t)*math.Exp(-t/(fd*0.5))
				})
			}
			if ga := sndGrainAmp * x / math.Sqrt(math.Max(1, r/40)); ga > 1e-4 {
				gf := 3200 + 3200*j
				if tok.Reasoning {
					gf *= 0.6
				}
				m.add(c, 0.012, ga, panOf(i)+0.3*(j-0.5), func(t float64) float64 {
					return sndSine(gf, t) * math.Sin(math.Pi*math.Min(1, t/0.004)) * math.Exp(-t/0.003)
				})
			}
		}
	}

	// 5. The flow: band-passed noise whose level follows flowMix and whose
	// centre rises with the rate. A state-variable filter, per channel. It
	// runs through the silent parts too: the noise sequence and the filter
	// state are functions of the sample index, and skipping the quiet would
	// change the texture where the flow later speaks.
	{
		var nl, nr rng = 0x1234567, 0x7654321
		var lowL, bandL, lowR, bandR float64
		for i := 0; i < m.n(); i++ {
			c := float64(i) / SampleRate
			r := rateAt(c)
			lvl := sndFlowAmp * flowMix(r)
			fc := math.Max(500, math.Min(4200, 900*math.Sqrt(math.Max(r, 1)/40)))
			// Constant-Q noise gains power with its centre; hold the level, let the colour move.
			lvl *= math.Sqrt(900 / fc)
			fq := 2 * math.Sin(math.Pi*fc/SampleRate)
			q := 1 / 1.3
			xl, xr := nl.next(), nr.next()
			lowL += fq * bandL
			bandL += fq * (xl - lowL - q*bandL)
			lowR += fq * bandR
			bandR += fq * (xr - lowR - q*bandR)
			if lvl > 0 {
				m.l[i] += lvl * bandL
				m.r[i] += lvl * bandR
			}
		}
	}

	// 6. The card: a low thunk and a strummed Amaj9. No sparkle — that was
	// the richer variant, and this is the minimal one.
	m.add(cardStart, 0.4, sndCardAmp, 0, func(t float64) float64 {
		f := 70 + 110*math.Exp(-t*22)
		return sndSine(f, t) * math.Exp(-t/0.12) * math.Min(1, t/0.002)
	})
	for k, f := range []float64{220, 329.63, 415.30, 493.88, 554.37, 659.25} {
		m.add(cardStart+0.035*float64(k), 3.5, sndCardAmp*0.35, -0.4+0.16*float64(k), sndChime(f, 2.4))
	}

	// Master: a short fade in, a longer fade out, a soft clip, then one gain
	// so the peak sits at -1 dBFS. The fade times are part of the sound; the
	// peak is what keeps an inter-sample spike in the mix from clipping the
	// int16.
	peak := 0.0
	for i := 0; i < m.n(); i++ {
		c := float64(i) / SampleRate
		g := math.Min(1, c/0.03) * math.Min(1, math.Max(0, (total-c)/0.8))
		m.l[i] = math.Tanh(1.2*m.l[i]*g) / 1.2
		m.r[i] = math.Tanh(1.2*m.r[i]*g) / 1.2
		peak = math.Max(peak, math.Max(math.Abs(m.l[i]), math.Abs(m.r[i])))
	}
	norm := 1.0
	if peak > 0 {
		norm = math.Pow(10, -1.0/20) / peak
	}
	out := make([]int16, n*2)
	for i := 0; i < n; i++ {
		out[i*2] = int16(math.Round(m.l[i] * norm * 32767))
		out[i*2+1] = int16(math.Round(m.r[i] * norm * 32767))
	}
	return out, nil
}

// mix is the stereo buffer voices are added into, in float so the master can
// normalise after the fact. l and r are one sample per clip sample.
type mix struct{ l, r []float64 }

func (m *mix) n() int { return len(m.l) }

// add places voice v (a function of seconds since its start) at t0 with a pan
// in [-1, 1]. Samples that fall outside the clip are dropped; the voice is
// not called for those, which is what keeps a closure that integrates phase
// locked to the samples that are actually stored.
func (m *mix) add(t0, length, amp, pan float64, v func(tau float64) float64) {
	gl, gr := panGains(pan)
	i0 := int(t0 * SampleRate)
	n := int(length * SampleRate)
	for k := 0; k < n; k++ {
		i := i0 + k
		if i < 0 {
			continue
		}
		if i >= m.n() {
			return
		}
		s := amp * v(float64(k)/SampleRate)
		m.l[i] += s * gl
		m.r[i] += s * gr
	}
}

func panGains(p float64) (float64, float64) {
	a := (p + 1) * math.Pi / 4
	return math.Cos(a) * math.Sqrt2, math.Sin(a) * math.Sqrt2
}

// rng is xorshift. The flow's noise is a function of the sample index and
// these seeds, not of the clock, so two renders of one tape match sample
// for sample.
type rng uint64

func (r *rng) next() float64 {
	x := uint64(*r)
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	*r = rng(x)
	return float64(x>>11)/float64(1<<53)*2 - 1
}

func hash01(i int) float64 {
	x := uint64(i)*0x9E3779B97F4A7C15 + 0x632BE59BD9B4E019
	x ^= x >> 31
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 29
	return float64(x>>11) / float64(1<<53)
}

func smoothstep(x float64) float64 {
	x = math.Max(0, math.Min(1, x))
	return x * x * (3 - 2*x)
}

func sndSine(f, tau float64) float64 { return math.Sin(sndTwoPi * f * tau) }

// sndChime is a small inharmonic bell. decay is the fundamental's time
// constant; the partials die faster, which is what makes it a strike rather
// than a tone.
func sndChime(f, decay float64) func(float64) float64 {
	parts := []struct{ m, a, d float64 }{{1, 1, 1}, {2.0, .45, .6}, {3.01, .2, .4}, {4.2, .1, .28}, {5.43, .05, .2}}
	return func(t float64) float64 {
		att := math.Min(1, t/0.003)
		s := 0.0
		for _, p := range parts {
			s += p.a * sndSine(f*p.m, t) * math.Exp(-t/(decay*p.d))
		}
		return att * s
	}
}

// flowMix is 0 where tokens are ticks and 1 where they are a texture.
func flowMix(r float64) float64 {
	if r <= 0 {
		return 0
	}
	return smoothstep((math.Log(r) - math.Log(sndTickRate)) / (math.Log(sndFlowRate) - math.Log(sndTickRate)))
}

// fracStep is one plateau of a stream's prefill fraction: from at (clip
// seconds) until the next step, the audible progress is v.
type fracStep struct {
	at float64
	v  float64
}

// progressSteps is the prefill fraction as a step function of clip time.
//
// The value at time t is the last progress row, in the tape's own order,
// whose clip time is at or before t — the row a scan of the slice would have
// overwritten the others with — capped at 1. Rows the window cut off, and
// rows with no total, never update it. Evaluated once per distinct row time
// rather than once per sample: the two agree everywhere, and the per-sample
// scan was samples × rows.
func progressSteps(req tape.RequestRecord, clipOf func(time.Duration) (float64, bool)) []fracStep {
	type ev struct {
		at float64
		v  float64
	}
	evs := make([]ev, 0, len(req.Progress))
	for _, p := range req.Progress {
		if p.Total <= 0 {
			continue
		}
		at, ok := clipOf(req.StartedAt + p.T)
		if !ok {
			continue
		}
		evs = append(evs, ev{at, float64(p.Processed+p.Cache) / float64(p.Total)})
	}
	if len(evs) == 0 {
		return nil
	}
	times := make([]float64, len(evs))
	for i, e := range evs {
		times[i] = e.at
	}
	sort.Float64s(times)
	steps := make([]fracStep, 0, len(times))
	for _, at := range times {
		if len(steps) > 0 && steps[len(steps)-1].at == at {
			continue
		}
		best := 0.0
		for _, e := range evs {
			if e.at <= at {
				best = e.v
			}
		}
		if best > 1 {
			best = 1
		}
		steps = append(steps, fracStep{at, best})
	}
	return steps
}

func fracAt(steps []fracStep, c float64) float64 {
	i := sort.Search(len(steps), func(i int) bool { return steps[i].at > c }) - 1
	if i < 0 {
		return 0
	}
	return steps[i].v
}

// writeWAV writes interleaved stereo int16 PCM at SampleRate. It is the
// mp4's second ffmpeg input and lives in the frame scratch directory, so it
// is removed with the frames.
func writeWAV(path string, pcm []int16) error {
	if len(pcm)%2 != 0 {
		return fmt.Errorf("render: wav: stereo buffer has %d samples", len(pcm))
	}
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("render: wav: create %s: %w", path, err)
	}
	defer f.Close()

	data := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(data[i*2:], uint16(s))
	}
	hdr := make([]byte, 44)
	copy(hdr, "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(36+len(data)))
	copy(hdr[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:], 2) // stereo
	binary.LittleEndian.PutUint32(hdr[24:], SampleRate)
	binary.LittleEndian.PutUint32(hdr[28:], SampleRate*4)
	binary.LittleEndian.PutUint16(hdr[32:], 4)  // block align
	binary.LittleEndian.PutUint16(hdr[34:], 16) // bits per sample
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], uint32(len(data)))
	if _, err := f.Write(hdr); err != nil {
		return fmt.Errorf("render: wav: write %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("render: wav: write %s: %w", path, err)
	}
	return nil
}
