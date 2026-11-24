package check

import "github.com/midagedev/toktape/internal/tape"

// The scorer: one run's verdicts reduced to the figures the card prints.
// They are computed here, once, from the records, so no renderer has to read
// the records to say how the run went.

// summarize reduces a run's records to its CheckSummary.
//
// Cases is how many records the run holds, Passed how many answered and
// passed every rule, Errors how many got no answer. A case that answered and
// failed is the difference, and is never counted as an error: the server said
// something, and it was wrong.
//
// A pair is a template suspect when its plain case passed and its templated
// case failed. That is the whole rule, and both halves are needed: a pair
// whose plain case failed says the model could not give the answer at all,
// and a case the server errored on says nothing about the template. Pairs
// are listed in set order.
func summarize(set *Set, recs []tape.CheckRecord) *tape.CheckSummary {
	s := &tape.CheckSummary{
		SetVersion: set.Version,
		SetSHA256:  set.SHA256,
		Cases:      len(recs),
	}
	byID := make(map[string]*tape.CheckRecord, len(recs))
	for i := range recs {
		r := &recs[i]
		switch {
		case r.Error != "":
			s.Errors++
		case r.Pass:
			s.Passed++
		}
		byID[r.CaseID] = r
	}
	for _, p := range set.Pairs {
		plain, templated := byID[p.Plain.ID], byID[p.Templated.ID]
		if plain == nil || templated == nil {
			continue // the run was cut before this pair finished
		}
		if plain.Error == "" && plain.Pass && templated.Error == "" && !templated.Pass {
			s.TemplateSuspects = append(s.TemplateSuspects, p.ID)
		}
	}
	return s
}
