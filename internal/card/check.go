package card

import (
	"fmt"
	"strings"

	"github.com/midagedev/toktape/internal/tape"
)

// The check card (2026-11-24) is what a `toktape check` run prints instead of
// the token-stream card. Nothing was generated for speed, so there is no
// Decode and no tok/s; the one question it answers is whether the serving
// path hands the model what it was asked and hands the client what the model
// said.
//
// Its figures are the CheckSummary's and nothing else, so a card re-rendered
// from a tape later says what the run said. What it refuses to do:
//   - an unanswered case is in no figure: Template counts only cases the
//     server answered, and the cases that got no answer are a row of their own;
//   - a pair is a suspect only when its plain case passed and its templated
//     case failed, and the row says that in the same words, so a reader never
//     has to look up what "suspect" means;
//   - a failure that is in no suspect pair is counted and named as such, not
//     dropped: the model failed the plain case, which is not the template's
//     fault and not the card's to hide.

// checkSuspectNote is the clause that defines a suspect, printed beside it.
const checkSuspectNote = "(plain ✓ templated ✗)"

// checkValueW is the room a row's value has beside its label.
const checkValueW = innerWidth - speedLabelW

// CheckRow is one labelled row of the check card.
type CheckRow struct {
	Label string
	Parts []string
}

// CheckRows derives the card's rows from s. A summary with no check figures
// gives the one row "Template ?" rather than invented zeros.
func CheckRows(s *tape.RunSummary) []CheckRow {
	c := s.Check
	if c == nil || c.Cases <= 0 {
		return []CheckRow{{Label: "Template", Parts: []string{unknown}}}
	}
	answered := c.Cases - c.Errors
	failed := answered - c.Passed

	var rows []CheckRow
	template := []string{fmt.Sprintf("%d/%d", c.Passed, answered)}
	switch n := len(c.TemplateSuspects); {
	case answered <= 0:
		template = []string{unknown}
	case n == 0 && failed == 0:
		template = append(template, "no suspect")
	case n == 0:
		template = append(template, "no suspect pair")
	default:
		word := "suspect: "
		if n > 1 {
			word = "suspects: "
		}
		inline := word + strings.Join(c.TemplateSuspects, ", ") + " " + checkSuspectNote
		if Width(strings.Join(template, " · ")+" · "+inline) <= checkValueW {
			template = append(template, inline)
			break
		}
		// More suspects than one row holds: the count and the definition here,
		// the names on a row of their own.
		template = append(template, fmt.Sprintf("%d suspects %s", n, checkSuspectNote))
		rows = append(rows, CheckRow{Label: "Template", Parts: template})
		rows = append(rows, CheckRow{Label: "Suspects", Parts: c.TemplateSuspects})
		template = nil
	}
	if template != nil {
		rows = append(rows, CheckRow{Label: "Template", Parts: template})
	}
	if rest := failed - len(c.TemplateSuspects); rest > 0 {
		rows = append(rows, CheckRow{Label: "Failed", Parts: []string{
			fmt.Sprintf("%d more", rest), "in pairs whose plain case did not pass"}})
	}
	if c.Errors > 0 {
		rows = append(rows, CheckRow{Label: "No answer", Parts: []string{
			fmt.Sprintf("%d of %d cases", c.Errors, c.Cases), "in no figure"}})
	}
	rows = append(rows, CheckRow{Label: "Cases", Parts: dropEmpty(
		plural(c.Cases, "case"), orUnknown(c.SetVersion), "sha256 "+shortSHA(c.SetSHA256))})
	return rows
}

// checkText renders the text card for a check run: the token card's frame,
// header and a MODEL / ENGINE identity block, then the check rows. The RIG,
// memory, host and flags blocks are absent because a check run reads none of
// them, and its tape carries no host line.
func checkText(s *tape.RunSummary) string {
	var rows []string
	for _, r := range CheckRows(s) {
		sep := " · "
		if r.Label == "Suspects" {
			sep = ", "
		}
		rows = append(rows, field(r.Label, speedLabelW, sep, r.Parts...)...)
	}
	identity := field("MODEL", blockLabelW, " · ", orUnknown(ModelLabel(s.Model)), orUnknown(s.Model.Quant))
	identity = append(identity, field("ENGINE", blockLabelW, " · ", engineString(s.Server))...)

	sections := [][]string{{headerLine(s)}, identity, rows}
	// The note is wrapped word by word and never truncated, as the decision
	// card's is: it is the user's own sentence about the run.
	if note := strings.TrimSpace(s.Note); note != "" {
		sections = append(sections, wrapMarked("", note))
	}
	sections = append(sections, []string{center(footerText, innerWidth)})
	return decisionFrame(sections)
}

// shortSHA is the first eight characters of a hex digest, "?" for none.
func shortSHA(sum string) string {
	if sum == "" {
		return unknown
	}
	if len(sum) > 8 {
		return sum[:8]
	}
	return sum
}
