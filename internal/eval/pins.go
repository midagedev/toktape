package eval

import "fmt"

// SourceDataset is one upstream Hugging Face dataset at a revision.
type SourceDataset struct {
	Repo     string
	Revision string
}

// Pin identifies a suite's items exactly: the upstream datasets at their
// revisions, and the hash of the canonical JSONL the sampling of them
// produces. A fetch that hashes to anything else is refused by name, so the
// items of two runs are the same items or the run says why not.
type Pin struct {
	Suite   string
	Sources []SourceDataset
	SHA256  string
	Items   int
	// PerStratum is the sample size per subject or category; 0 for a suite
	// that takes every item.
	PerStratum int
}

// Seed is the seed of the sampling's random generator.
const Seed = 0

// Pins are the suites' items as modelbench's fetch_data.py sampled them on
// 2026-11-13 (its MANIFEST.json records the revisions and the hashes).
var Pins = map[string]Pin{
	SuiteKMMLU: {
		Suite:      SuiteKMMLU,
		Sources:    []SourceDataset{{"HAERAE-HUB/KMMLU", "d61b3f19e552c576bf5960dd24289763edc36a88"}},
		SHA256:     "acd548a8ee154c40233ab4c23301f3e745b2aca8f6af3b2170e334dc5ee9d7ad",
		Items:      450,
		PerStratum: 10,
	},
	SuiteMMLUPro: {
		Suite:      SuiteMMLUPro,
		Sources:    []SourceDataset{{"TIGER-Lab/MMLU-Pro", "b189ec765aa7ed75c8acfea42df31fdae71f97be"}},
		SHA256:     "3f433cb65984cb0cbb84aca76ded3a52c69a0d942bb3527a7b29da0b96508a73",
		Items:      420,
		PerStratum: 30,
	},
	SuiteHumanEval: {
		Suite: SuiteHumanEval,
		Sources: []SourceDataset{
			{"evalplus/humanevalplus", "d32357cf319e50e9c8d8dab5ea876c72b0fd321b"},
			{"openai/openai_humaneval", "7dce6050a7d6d172f3cc5c32aa97f52fa1a2e544"},
		},
		SHA256: "fea044acb1c1378110bd9bee878612f820c23a45916ed5ff9b848bcf59a4f41a",
		Items:  164,
	},
}

// brokenPlus are the tasks whose plus test in evalplus/humanevalplus cannot
// pass even with the dataset's own canonical solution; their plus test is the
// base test, so the task counts the same on both rows.
var brokenPlus = map[string]string{
	"HumanEval/32": "check() calls _poly(*candidate(*inp), inp): unpacks the returned float",
}

// Revision is the text a tape records as DataRevision.
func (p Pin) Revision() string {
	s := ""
	for i, src := range p.Sources {
		if i > 0 {
			s += " + "
		}
		s += src.Repo + "@" + src.Revision
	}
	return s
}

// DataMismatchError is a fetch whose sampled items hash to something other
// than the pin: the upstream files at the pinned revision changed, a cached
// file is damaged, or the sampling differs from the one the pin was made with.
type DataMismatchError struct {
	Suite, Got, Want string
}

func (e *DataMismatchError) Error() string {
	return fmt.Sprintf("the %s items hash to %s, the pin says %s: the data is not the items other runs were asked", e.Suite, e.Got, e.Want)
}
