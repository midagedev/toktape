package eval

import (
	"slices"
	"testing"
)

// The expected values below were printed by CPython's random module
// (random.Random(0).getrandbits(32), .sample(range(n), k), .shuffle).
func TestRandomMatchesCPython(t *testing.T) {
	r := NewRandom(0)
	got := make([]uint32, 5)
	for i := range got {
		got[i] = r.getrandbits(32)
	}
	if want := []uint32{3626764237, 1654615998, 3255389356, 3823568514, 1806341205}; !slices.Equal(got, want) {
		t.Fatalf("getrandbits(32) = %v, want %v", got, want)
	}

	r = NewRandom(0)
	if got, want := r.SampleRange(1000, 10), []int{864, 394, 776, 911, 430, 41, 265, 988, 523, 497}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(1000), 10) = %v, want %v", got, want)
	}
	// n = 50 is under the set-size cutoff for k = 10 (85): the pool strategy.
	if got, want := r.SampleRange(50, 10), []int{25, 19, 30, 22, 37, 13, 32, 8, 18, 42}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(50), 10) = %v, want %v", got, want)
	}
	if got, want := r.SampleRange(3000, 30)[:8], []int{388, 2532, 1026, 2181, 2888, 2465, 601, 1270}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(3000), 30)[:8] = %v, want %v", got, want)
	}
	x := make([]int, 20)
	for i := range x {
		x[i] = i
	}
	r.Shuffle(len(x), func(i, j int) { x[i], x[j] = x[j], x[i] })
	if want := []int{18, 19, 17, 7, 4, 16, 6, 8, 9, 14, 1, 13, 5, 11, 3, 10, 15, 0, 12, 2}; !slices.Equal(x, want) {
		t.Fatalf("shuffle = %v, want %v", x, want)
	}

	r = NewRandom(7)
	if got, want := r.SampleRange(5, 3), []int{2, 1, 3}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(5), 3) = %v, want %v", got, want)
	}
	if got, want := r.SampleRange(300, 3), []int{24, 37, 274}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(300), 3) = %v, want %v", got, want)
	}

	// 150 is over the set-size cutoff for k = 10 and under it for k = 30 (21 +
	// 4^4 = 277): the pool strategy, which a cutoff computed from 2k, not 3k,
	// would leave for the selected set.
	r = NewRandom(3)
	if got, want := r.SampleRange(150, 30), []int{60, 139, 33, 94, 121, 16, 3, 120, 66, 59, 49, 142, 145, 101, 38, 140, 135, 99, 143, 144, 40, 10, 77, 132, 131, 105, 110, 34, 149, 76}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(150), 30) = %v, want %v", got, want)
	}
	r = NewRandom(3)
	if got, want := r.SampleRange(80, 10), []int{30, 75, 69, 16, 47, 60, 8, 1, 74, 33}; !slices.Equal(got, want) {
		t.Fatalf("sample(range(80), 10) = %v, want %v", got, want)
	}

	// A seed wider than 32 bits keys two words.
	r = NewRandom(1<<33 + 5)
	if got, want := []uint32{r.getrandbits(32), r.getrandbits(32), r.getrandbits(32)}, []uint32{3185278367, 1209197118, 3089592080}; !slices.Equal(got, want) {
		t.Fatalf("seed 2**33+5: %v, want %v", got, want)
	}
}
