package originfrontier

// A fixed-size HyperLogLog estimates distinct successful HTML bodies without
// retaining an unbounded digest index. Each shard owns its registers; a read
// merges register maxima. The estimate is explicitly labelled in metrics.
import (
	"math"
	"math/bits"
)

const contentPrecision = 14
const contentRegisters = 1 << contentPrecision

type contentCardinality [contentRegisters]byte

func (s *contentCardinality) add(digest string) {
	if digest == "" {
		return
	}
	h := URLFingerprint(digest)
	index := h >> (64 - contentPrecision)
	rank := byte(min(bits.LeadingZeros64(h<<contentPrecision)+1, 65-contentPrecision))
	if rank > s[index] {
		s[index] = rank
	}
}
func (s *contentCardinality) merge(other []byte) {
	for i, v := range other {
		if i >= len(s) {
			break
		}
		if v > s[i] {
			s[i] = v
		}
	}
}
func (s *contentCardinality) estimate() int64 {
	sum := 0.0
	zeros := 0
	for _, v := range s {
		sum += math.Ldexp(1, -int(v))
		if v == 0 {
			zeros++
		}
	}
	m := float64(contentRegisters)
	estimate := (0.7213 / (1 + 1.079/m)) * m * m / sum
	if estimate <= 2.5*m && zeros > 0 {
		estimate = m * math.Log(m/float64(zeros))
	}
	return int64(math.Round(estimate))
}
