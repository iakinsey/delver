package frontierworker

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

// Frozen copy of the previous filtering path, including capacity borrowing.
func copiedCandidateClass(cs []frontier.Candidate, positions []int, match func(frontier.Candidate) bool) ([]frontier.Candidate, []int) {
	var subset []frontier.Candidate
	var mapped []int
	for i, c := range cs {
		if match(c) {
			subset = append(subset, c)
			at := i
			if len(positions) > 0 {
				at = positions[i]
			}
			mapped = append(mapped, at)
		}
	}
	if len(subset) == 0 {
		return cs, positions
	}
	return subset, mapped
}

func TestCandidateClassPreservesSelectionAndBorrowing(t *testing.T) {
	// Every retry/repetition assignment across six entries, both requested classes,
	// and every built-in traversal strategy. Include equal scores/depths and reserves.
	for bits := 0; bits < 4096; bits++ {
		cs := make([]frontier.Candidate, 6)
		scores := map[string]float64{}
		for i := range cs {
			host := fmt.Sprintf("host%d.test", i%3)
			cs[i] = frontier.Candidate{Request: message.FetcherRequest{URI: fmt.Sprint(i), Host: host, Attempt: (bits >> (2 * i)) & 1, Depth: i % 3}, Repeated: bits>>(2*i+1)&1 != 0}
			scores[host] = float64(i % 2)
		}
		for _, retry := range []bool{false, true} {
			for _, repeated := range []bool{false, true} {
				retryMatch := func(c frontier.Candidate) bool { return (c.Request.Attempt > 0) == retry }
				repeatedMatch := func(c frontier.Candidate) bool { return c.Repeated == repeated }
				old, op := copiedCandidateClass(cs, nil, retryMatch)
				got, gp := selectCandidateClass(cs, nil, false, retryMatch)
				old, op = copiedCandidateClass(old, op, repeatedMatch)
				got, gp = selectCandidateClass(got, gp, false, repeatedMatch)
				if !reflect.DeepEqual(old, got) {
					t.Fatalf("class differs bits=%d", bits)
				}
				for _, strategy := range []frontier.Strategy{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
					for _, step := range []uint64{0, 4} {
						a, b := strategy.Select(old, "host0.test", step, scores), strategy.Select(got, "host0.test", step, scores)
						if len(op) > 0 {
							a = op[a]
						}
						if len(gp) > 0 {
							b = gp[b]
						}
						if a != b {
							t.Fatalf("selected original index differs bits=%d strategy=%s", bits, strategy)
						}
					}
				}
			}
		}
	}
}

func TestCandidateClassKeepsCustomSelectorCopy(t *testing.T) {
	cs := []frontier.Candidate{{Request: message.FetcherRequest{URI: "original"}}}
	got, positions := selectCandidateClass(cs, nil, true, func(frontier.Candidate) bool { return true })
	got[0].Request.URI = "modified"
	if cs[0].Request.URI != "original" || len(positions) != 1 || positions[0] != 0 {
		t.Fatal("custom selection aliases candidate window")
	}
}

func BenchmarkCandidateClassFiltering(b *testing.B) {
	for _, mixed := range []bool{false, true} {
		b.Run(fmt.Sprintf("mixed=%v", mixed), func(b *testing.B) {
			cs := make([]frontier.Candidate, 10000)
			for i := range cs {
				cs[i].Repeated = mixed && i%10 == 0
			}
			match := func(c frontier.Candidate) bool { return !c.Repeated }
			for _, legacy := range []bool{true, false} {
				b.Run(fmt.Sprintf("copied=%v", legacy), func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						var selected []frontier.Candidate
						if legacy {
							selected, _ = copiedCandidateClass(cs, nil, match)
						} else {
							selected, _ = selectCandidateClass(cs, nil, false, match)
						}
						if len(selected) == 0 {
							b.Fatal("lost normal class")
						}
					}
				})
			}
		})
	}
}
