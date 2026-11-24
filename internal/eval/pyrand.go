package eval

import (
	"math"
	"math/bits"
)

// Random is CPython's random.Random(seed) for an integer seed: the Mersenne
// Twister, seeded the way random.seed(int) seeds it, and the three methods
// the sampler uses (getrandbits, sample over a range, shuffle) with their
// exact algorithms. The data sample must be the one fetch_data.py drew, item
// for item, and that script's only source of randomness is this generator, so
// the generator is reproduced rather than approximated.
type Random struct {
	state [624]uint32
	index int
}

// NewRandom seeds the generator like random.Random(seed) for seed >= 0.
func NewRandom(seed uint64) *Random {
	r := &Random{}
	// random.seed(int): the key is the 32-bit little-endian words of abs(seed),
	// one word for 0.
	key := []uint32{uint32(seed)}
	if seed>>32 != 0 {
		key = append(key, uint32(seed>>32))
	}
	r.initByArray(key)
	return r
}

func (r *Random) initGenrand(s uint32) {
	r.state[0] = s
	for i := 1; i < 624; i++ {
		r.state[i] = 1812433253*(r.state[i-1]^(r.state[i-1]>>30)) + uint32(i)
	}
	r.index = 624
}

func (r *Random) initByArray(key []uint32) {
	r.initGenrand(19650218)
	i, j := 1, 0
	k := max(624, len(key))
	for ; k > 0; k-- {
		r.state[i] = (r.state[i] ^ ((r.state[i-1] ^ (r.state[i-1] >> 30)) * 1664525)) + key[j] + uint32(j)
		i++
		j++
		if i >= 624 {
			r.state[0] = r.state[623]
			i = 1
		}
		if j >= len(key) {
			j = 0
		}
	}
	for k = 623; k > 0; k-- {
		r.state[i] = (r.state[i] ^ ((r.state[i-1] ^ (r.state[i-1] >> 30)) * 1566083941)) - uint32(i)
		i++
		if i >= 624 {
			r.state[0] = r.state[623]
			i = 1
		}
	}
	r.state[0] = 0x80000000
	r.index = 624
}

func (r *Random) genrand() uint32 {
	if r.index >= 624 {
		const upper, lower, matrixA = 0x80000000, 0x7fffffff, 0x9908b0df
		mag := [2]uint32{0, matrixA}
		var kk int
		for kk = 0; kk < 624-397; kk++ {
			y := (r.state[kk] & upper) | (r.state[kk+1] & lower)
			r.state[kk] = r.state[kk+397] ^ (y >> 1) ^ mag[y&1]
		}
		for ; kk < 623; kk++ {
			y := (r.state[kk] & upper) | (r.state[kk+1] & lower)
			r.state[kk] = r.state[kk+(397-624)] ^ (y >> 1) ^ mag[y&1]
		}
		y := (r.state[623] & upper) | (r.state[0] & lower)
		r.state[623] = r.state[396] ^ (y >> 1) ^ mag[y&1]
		r.index = 0
	}
	y := r.state[r.index]
	r.index++
	y ^= y >> 11
	y ^= (y << 7) & 0x9d2c5680
	y ^= (y << 15) & 0xefc60000
	y ^= y >> 18
	return y
}

// getrandbits is random.getrandbits(k) for 0 <= k <= 32.
func (r *Random) getrandbits(k int) uint32 {
	if k == 0 {
		return 0
	}
	return r.genrand() >> (32 - k)
}

// randBelow is random._randbelow(n) for 0 < n < 2**32: draw bit_length(n)
// bits until the draw is below n.
func (r *Random) randBelow(n int) int {
	k := bits.Len(uint(n))
	v := int(r.getrandbits(k))
	for v >= n {
		v = int(r.getrandbits(k))
	}
	return v
}

// SampleRange is random.sample(range(n), k): k distinct indexes of 0..n-1 in
// the order the draw picked them. It follows CPython's two strategies, the
// pool for a small population and the selected-set for a large one, because
// they consume the generator differently.
func (r *Random) SampleRange(n, k int) []int {
	if k < 0 || k > n {
		panic("eval: sample larger than population")
	}
	result := make([]int, k)
	setsize := 21
	if k > 5 {
		setsize += powInt(4, int(math.Ceil(math.Log(float64(k*3))/math.Log(4))))
	}
	if n <= setsize {
		pool := make([]int, n)
		for i := range pool {
			pool[i] = i
		}
		for i := 0; i < k; i++ {
			j := r.randBelow(n - i)
			result[i] = pool[j]
			pool[j] = pool[n-i-1]
		}
		return result
	}
	selected := make(map[int]bool, k)
	for i := 0; i < k; i++ {
		j := r.randBelow(n)
		for selected[j] {
			j = r.randBelow(n)
		}
		selected[j] = true
		result[i] = j
	}
	return result
}

// Shuffle is random.shuffle on a list of n items, as the swaps it makes:
// swap(i, j) is called in the order the algorithm swaps.
func (r *Random) Shuffle(n int, swap func(i, j int)) {
	for i := n - 1; i >= 1; i-- {
		j := r.randBelow(i + 1)
		swap(i, j)
	}
}

func powInt(b, e int) int {
	v := 1
	for ; e > 0; e-- {
		v *= b
	}
	return v
}
