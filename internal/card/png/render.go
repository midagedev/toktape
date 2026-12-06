package png

import (
	"fmt"
	"image"
	"sort"

	"github.com/midagedev/toktape/internal/tape"
)

// draw paints the whole card. The order is back to front: panel, rules, then
// every band top to bottom.
func (c *canvas) draw(s *tape.RunSummary) {
	ct := build(s)

	c.fill(image.Rect(0, 0, Width, Height), colBase)
	panel := image.Rect(panelInset, panelTop, Width-panelInset, panelBottom)
	// A 1px border is two fills, not a stroke: the outer rounded rect in the
	// border colour, then the same shape inset by one pixel in the panel
	// colour. A rasterised 1px stroke would be a grey smear at this radius.
	c.roundRect("panel.border", panel, panelRadius, colBorder)
	c.roundRect("panel", panel.Inset(1), panelRadius-1, colPanel)

	c.drawHeader(ct)
	c.hairline("rule.header", contentL, contentR, bandHeroTop, colBorder)
	c.drawHero(ct)
	c.hairline("rule.hero", contentL, contentR, bandMemTop, colBorder)
	c.drawMemory(ct)
	c.drawIdent(ct)
	c.drawStrip(ct)
}

// ---------------------------------------------------------------- header ---

func (c *canvas) drawHeader(ct *content) {
	// Wordmark. Two runs, one colour change: the only branding on the card,
	// and the reason it needs no logo.
	markBase := bandHeaderTop + 38
	r := c.text(textOpts{
		id: "header.wordmark.tok", s: "tok", x: contentL, baseline: markBase,
		style: stWordmark, src: solid(colAccent),
	})
	r = c.text(textOpts{
		id: "header.wordmark.tape", s: "tape", x: r.Max.X, baseline: markBase,
		style: stWordmark, src: solid(colText),
	})
	c.text(textOpts{
		id: "header.version", s: ct.version, x: r.Max.X + 14, baseline: markBase,
		style: stVersion, src: solid(colDim),
	})

	c.text(textOpts{
		id: "header.runid", s: ct.runID, x: contentL, baseline: bandHeaderTop + 62,
		style: stRunID, src: solid(colFaint), maxW: heroSplitX - contentL - 20,
	})

	// Right: when the run happened, and on what. The model's name is the
	// identity band's first line now (2026-09-19), so this side carries the
	// run's moment instead — and never the hostname: the published view
	// strips the machine's name, and a card must not change shape between
	// the local and the published render. Both lines are dropped when
	// unobserved rather than drawn as "?".
	if ct.when != "" {
		c.text(textOpts{
			id: "header.when", s: ct.when, x: contentR, baseline: bandHeaderTop + 34,
			style: stIdentSub, src: solid(colDim), align: alignRight, maxW: contentR - heroSplitX,
		})
	}
	if ct.os != "" {
		c.text(textOpts{
			id: "header.os", s: ct.os, x: contentR, baseline: bandHeaderTop + 60,
			style: stMicro, src: solid(colFaint), align: alignRight, maxW: contentR - heroSplitX,
		})
	}
}

// ------------------------------------------------------------------ hero ---

func (c *canvas) drawHero(ct *content) {
	c.vrule("hero.split", heroSplitX, heroRuleTop, heroRuleBottom, colBorder)

	c.drawHeroCol("hero.left", ct.left, contentL, heroSplitX-heroGutter, func(x0, x1 int) image.Image {
		// The card's single accent gradient, Accent → AccentHigh across the
		// decode number. Nothing else on the card ramps.
		return hGradient{x0: x0, x1: x1, c0: colAccent, c1: colAccentHigh}
	})
	c.drawHeroCol("hero.right", ct.right, heroRightX, contentR, func(int, int) image.Image {
		// Prefill is a primary figure, not an accent one: the accent is the
		// decode rate's alone, as in the TUI's emphasis contract.
		return solid(colText)
	})
}

func (c *canvas) drawHeroCol(id string, h heroCol, x0, x1 int, src func(int, int) image.Image) {
	maxW := x1 - x0

	c.text(textOpts{
		id: id + ".eyebrow", s: h.eyebrow, x: x0, baseline: heroEyebrowBase,
		style: stEyebrow, src: solid(colDim), maxW: maxW,
	})

	numW := c.measure(h.number, stHero)
	c.text(textOpts{
		id: id + ".number", s: h.number, x: x0, baseline: heroNumberBase,
		style: stHero, src: src(x0, x0+numW),
	})
	c.text(textOpts{
		id: id + ".unit", s: h.unit, x: x0 + numW + heroUnitGap, baseline: heroNumberBase,
		style: stHeroUnit, src: solid(colDim),
	})

	c.text(textOpts{
		id: id + ".sub1", s: pickWidest(c, h.sub1, h.sub1Fallbacks, stBody, maxW), x: x0, baseline: heroSub1Base,
		style: stBody, src: solid(colDim), maxW: maxW,
	})
	c.text(textOpts{
		id: id + ".sub2", s: pickWidest(c, h.sub2, h.sub2Fallbacks, stBody, maxW), x: x0, baseline: heroSub2Base,
		style: stBody, src: solid(colFaint), maxW: maxW,
	})
}

// pickWidest returns the first of want and its fallbacks that measures inside
// maxW in st, or the last one when none does — which textOpts then truncates,
// as it did before there were fallbacks. The style is a parameter since the
// identity band joined the hero sub-lines on this mechanism (2026-09-19): its
// lines are picked at stIdent, the hero's at stBody.
//
// The measurement is the canvas's, not a character count: the card is set in a
// proportional face, so "fits" is a question only the rasteriser can answer
// and a rule of thumb here would be wrong on exactly the long names it exists
// for.
func pickWidest(c *canvas, want string, fallbacks []string, st textStyle, maxW int) string {
	if c.measure(want, st) <= maxW {
		return want
	}
	for _, alt := range fallbacks {
		if alt != "" && c.measure(alt, st) <= maxW {
			return alt
		}
	}
	if n := len(fallbacks); n > 0 && fallbacks[n-1] != "" {
		return fallbacks[n-1]
	}
	return want
}

// narrowest is the width of the narrowest spelling of l in st: the room a line
// that falls back through its spellings is sure to have, which is what a
// neighbour that must not crowd it reserves. It is not the last fallback's: the
// memory summary's chain ends on the layout word, and the bare figure before it
// is narrower.
func narrowest(c *canvas, l fallbackLine, st textStyle) int {
	w := c.measure(l.preferred, st)
	for _, alt := range l.fallbacks {
		if alt != "" {
			w = min(w, c.measure(alt, st))
		}
	}
	return w
}

// ---------------------------------------------------------------- memory ---

func (c *canvas) drawMemory(ct *content) {
	label := c.text(textOpts{
		id: "memory.label", s: "memory placement", x: contentL, baseline: memLabelBase,
		style: stEyebrow, src: solid(colDim),
	})
	// The placed/RSS total sits on the label row, between the section name and
	// the pills: the legend row below needs its whole width once the VRAM
	// breakdown is in it. It is a measured line (2026-09-19): pickWidest
	// drops its trailing parts whole against the width the pill row leaves,
	// rather than letting the truncation cut inside a number.
	sumX := label.Max.X + 24
	// The pill row may not take the summary's last spelling away (recgap2,
	// 2026-12-06): it gives up pills, lowest priority first, until the row
	// leaves the narrowest spelling its room and the gap before the pills.
	// It goes one further while that keeps the figure's noun (recgap3,
	// 2026-12-06): the room is first the one "46.6 GiB placed" needs, and only
	// when the pinned pills cannot leave that, the narrowest spelling's.
	roomFor := func(w int) int { return contentR - (sumX + w + pillGap) }
	floor := roomFor(narrowest(c, ct.sum, stSmall))
	budget := floor
	if ct.sumKeep != "" {
		budget = roomFor(c.measure(ct.sumKeep, stSmall))
	}
	pillsLeft := c.drawPills("memory.pill", ct.pills, contentR, memPillTop, budget, floor)
	sumW := pillsLeft - pillGap - sumX
	c.text(textOpts{
		id: "memory.sum", s: pickWidest(c, ct.sum.preferred, ct.sum.fallbacks, stSmall, sumW),
		x: sumX, baseline: memLabelBase,
		style: stSmall, src: solid(colFaint), maxW: sumW,
	})

	bar := image.Rect(contentL, memBarTop, contentR, memBarTop+memBarHeight)
	mask := roundRectMask(bar, memBarRadius)
	// The track is drawn first so an unobserved or partial placement still
	// reads as a bar with a hole in it rather than as nothing at all.
	c.maskedFill("memory.bar.track", bar, bar, mask, colSurface)

	var total int64
	for _, seg := range ct.segments {
		total += seg.bytes
	}
	if total > 0 {
		x := bar.Min.X
		for i, seg := range ct.segments {
			end := bar.Max.X
			if i < len(ct.segments)-1 {
				end = x + int(float64(bar.Dx())*float64(seg.bytes)/float64(total))
			}
			// The last segment absorbs the rounding so the bar always ends
			// exactly at the content edge.
			c.drawSegment(segmentID(i), bar, image.Rect(x, bar.Min.Y, end, bar.Max.Y), mask, seg)
			x = end
		}
	}

	c.drawLegend(ct)
}

// drawSegment paints one device segment, subdividing it into weights | kv |
// compute when the placement reported the split. The divisions are 1px of
// panel colour so the three steps read as parts of one device, not as three
// devices.
func (c *canvas) drawSegment(id string, bar, r image.Rectangle, mask *image.Alpha, seg segment) {
	c.record(id, "rect", r, seg.label)
	if len(seg.parts) == 0 || seg.bytes <= 0 {
		c.maskedFill(id+".fill", bar, r, mask, seg.col)
		return
	}
	x := r.Min.X
	for i, part := range seg.parts {
		end := r.Max.X
		if i < len(seg.parts)-1 {
			end = x + int(float64(r.Dx())*float64(part.bytes)/float64(seg.bytes))
		}
		c.maskedFill(fmt.Sprintf("%s.part%d", id, i), bar, image.Rect(x, r.Min.Y, end, r.Max.Y), mask, part.col)
		if i > 0 && x > r.Min.X {
			c.maskedFill(fmt.Sprintf("%s.div%d", id, i), bar, image.Rect(x, r.Min.Y, x+1, r.Max.Y), mask, colPanel)
		}
		x = end
	}
}

func segmentID(i int) string {
	return fmt.Sprintf("memory.bar.seg%d", i)
}

// drawLegend lays the segment key out left to right across the full content
// width: first one entry per device, then the VRAM breakdown that explains the
// lightness steps inside each GPU segment. Entries that will not fit are
// dropped rather than overprinted.
func (c *canvas) drawLegend(ct *content) {
	if !ct.hasPlaced {
		c.text(textOpts{
			id: "memory.legend.none", s: "no placement observed", x: contentL, baseline: memLegendBase,
			style: stSmall, src: solid(colFaint), maxW: contentW,
		})
		return
	}

	entries := make([]legendEntry, 0, len(ct.segments)+len(ct.breakdown))
	for _, seg := range ct.segments {
		// A segment that carries its own entries names its halves itself: the
		// host's "ram" and "disk" say what one "CPU 388.1 GiB" could not.
		if len(seg.legend) > 0 {
			entries = append(entries, seg.legend...)
			continue
		}
		entries = append(entries, legendEntry{label: seg.label + " " + seg.size, col: seg.col})
	}
	entries = append(entries, ct.breakdown...)

	x := contentL
	for i, e := range entries {
		w := memLegendSwatch + memLegendGap + c.measure(e.label, stSmall)
		if x+w > contentR {
			break
		}
		sw := image.Rect(x, memLegendBase-memLegendSwatch, x+memLegendSwatch, memLegendBase)
		c.roundRect(fmt.Sprintf("memory.legend.swatch%d", i), sw, 2.5, e.col)
		c.text(textOpts{
			id: fmt.Sprintf("memory.legend.text%d", i), s: e.label,
			x: x + memLegendSwatch + memLegendGap, baseline: memLegendBase,
			style: stSmall, src: solid(colText),
		})
		x += w + memLegendSpacing
	}
}

// The pill's own measures: height and radius are memPillHeight and half of it,
// the text sits padX in from each end, and neighbours are gap apart. pillGap is
// the space the row leaves before the placement summary.
const (
	pillPadX = 12
	pillSep  = 10
	pillGap  = 24
)

// drawPills lays a row of pills out right to left ending at rightX and
// returns the x the row starts at, so the caller knows what space is left.
//
// The row is at most budget wide (recgap2, 2026-12-06). When the pills do not
// fit, the lowest-priority ones are given up (givenUp: the order is written at
// pillRank*) and one more pill, "+N", says how many, at the row's right end. A
// pinned pill is never given up; if only those and "+N" are left and still do
// not fit, the row is drawn at the width they need.
//
// budget is the room the caller would like and floor the room it must have
// (recgap3, 2026-12-06; floor >= budget): the row gives up pills for budget,
// and when even the pinned ones and "+N" do not fit in it, for floor instead.
func (c *canvas) drawPills(idPrefix string, pills []pill, rightX, top, budget, floor int) int {
	const padX, gap = pillPadX, pillSep

	widths := make([]int, len(pills))
	for i, p := range pills {
		widths[i] = c.measure(p.text, stPill) + 2*padX
	}
	shown, hidden := choosePills(pills, widths, gap, budget, floor, func(n int) int {
		return c.measure(fmt.Sprintf("+%d", n), stPill) + 2*padX
	})

	row := make([]pill, 0, len(pills)+1)
	rowW := make([]int, 0, len(pills)+1)
	rowID := make([]string, 0, len(pills)+1)
	for i, p := range pills {
		if shown[i] {
			row, rowW, rowID = append(row, p), append(rowW, widths[i]), append(rowID, fmt.Sprintf("%s%d", idPrefix, i))
		}
	}
	if hidden > 0 {
		p := pill{text: fmt.Sprintf("+%d", hidden), col: colDim}
		row, rowW, rowID = append(row, p), append(rowW, c.measure(p.text, stPill)+2*padX), append(rowID, idPrefix+".more")
	}

	totalW := 0
	for _, w := range rowW {
		totalW += w
	}
	if len(row) > 1 {
		totalW += gap * (len(row) - 1)
	}

	left := rightX - totalW
	x := left
	baseline := top + memPillHeight - 9
	for i, p := range row {
		r := image.Rect(x, top, x+rowW[i], top+memPillHeight)
		fill := alpha(p.col, 0x2b)
		if p.bg.A != 0 {
			fill = p.bg
		}
		c.roundRect(rowID[i]+".bg", r, float32(memPillHeight)/2, fill)
		c.record(rowID[i], "pill", r, p.text)
		c.text(textOpts{
			id: rowID[i] + ".text", s: p.text,
			x: x + padX, baseline: baseline, style: stPill, src: solid(p.col),
		})
		x += rowW[i] + gap
	}
	return left
}

// choosePills is givenUp for the room the caller would like, and for the room it
// must have when the pinned pills cannot leave the first (recgap3, 2026-12-06):
// a row of only pinned pills and "+N" still wider than budget is given up again
// against floor, which is the looser of the two.
func choosePills(pills []pill, widths []int, gap, budget, floor int, moreW func(int) int) (shown []bool, hidden int) {
	shown, hidden = givenUp(pills, widths, gap, budget, moreW)
	if rowWidth(pills, widths, shown, hidden, gap, moreW) > budget {
		shown, hidden = givenUp(pills, widths, gap, floor, moreW)
	}
	return shown, hidden
}

// givenUp decides which pills a row of at most budget keeps: shown[i] is false
// for a pill that is given up, hidden counts them. moreW is the width of the
// "+N" pill that says N were. Pills are given up one at a time, lowest
// priority first (pillRank*), and the width is checked with the "+N" pill and
// its gap counted, so a row that fits only because it dropped a pill is not
// pushed over by the pill that announces it.
func givenUp(pills []pill, widths []int, gap, budget int, moreW func(int) int) (shown []bool, hidden int) {
	shown = make([]bool, len(pills))
	order := make([]int, 0, len(pills))
	for i, p := range pills {
		shown[i] = true
		if !p.pinned {
			order = append(order, i)
		}
	}
	// lowest first: colour, then kind rank, then position (the earlier goes)
	sort.SliceStable(order, func(a, b int) bool {
		pa, pb := pills[order[a]], pills[order[b]]
		if pa.severity() != pb.severity() {
			return pa.severity() < pb.severity()
		}
		return pa.rank < pb.rank
	})
	width := func() int { return rowWidth(pills, widths, shown, hidden, gap, moreW) }
	for _, i := range order {
		if width() <= budget {
			break
		}
		shown[i] = false
		hidden++
	}
	return shown, hidden
}

// rowWidth is the width of the row a choice of pills makes: the shown ones, and
// the "+N" pill when any were given up, with the gaps between them.
func rowWidth(pills []pill, widths []int, shown []bool, hidden, gap int, moreW func(int) int) int {
	w, n := 0, 0
	for i := range pills {
		if shown[i] {
			w += widths[i]
			n++
		}
	}
	if hidden > 0 {
		w += moreW(hidden)
		n++
	}
	if n > 1 {
		w += gap * (n - 1)
	}
	return w
}

// ----------------------------------------------------------------- ident ---

// drawIdent paints the identity band (2026-09-19): the model, the rig and the
// engine, one line each at 26 px, each picked by measurement against the full
// content width — the hero sub-lines' pickWidest mechanism at stIdent.
func (c *canvas) drawIdent(ct *content) {
	c.text(textOpts{
		id: "ident.model", s: pickWidest(c, ct.ident1.preferred, ct.ident1.fallbacks, stIdent, contentW),
		x: contentL, baseline: identLine1Base, style: stIdent, src: solid(colText), maxW: contentW,
	})
	c.text(textOpts{
		id: "ident.modelsub", s: ct.identSub, x: contentL, baseline: identSubBase,
		style: stIdentSub, src: solid(colFaint), maxW: contentW,
	})
	c.text(textOpts{
		id: "ident.rig", s: pickWidest(c, ct.ident2.preferred, ct.ident2.fallbacks, stIdent, contentW),
		x: contentL, baseline: identLine2Base, style: stIdent, src: solid(colText), maxW: contentW,
	})
	c.text(textOpts{
		id: "ident.engine", s: pickWidest(c, ct.ident3.preferred, ct.ident3.fallbacks, stIdent, contentW),
		x: contentL, baseline: identLine3Base, style: stIdent, src: solid(colText), maxW: contentW,
	})
}

// ----------------------------------------------------------------- strip ---

func (c *canvas) drawStrip(ct *content) {
	c.hairline("rule.strip", contentL, contentR, stripRuleY, colBorder)
	// The mark is set in the column labels' voice, not in an accent colour: it
	// is a provenance note, and shouting it would read as a badge the tool
	// awarded itself.
	c.text(textOpts{
		id: "strip.verified", s: "verified by toktape", x: contentL, baseline: stripFootBase,
		style: stColLabel, src: solid(colFaint),
	})
	c.text(textOpts{
		id: "strip.credit", s: creditText, x: contentR, baseline: stripFootBase,
		style: stMicro, src: solid(colFaint), align: alignRight,
	})
}

// creditText is the card's last line, the same string the text card ends with.
const creditText = "toktape · github.com/midagedev/toktape"
