package frontierworker

import "github.com/iakinsey/delver/frontier"

// selectCandidateClass borrows unused capacity when the requested class is empty.
// Built-in selectors are read-only, so a uniform class needs no copied window.
// Custom selectors retain their independent selection slice.
func selectCandidateClass(candidates []frontier.Candidate, positions []int, copyUniform bool, match func(frontier.Candidate) bool) ([]frontier.Candidate, []int) {
	count := 0
	for _, c := range candidates {
		if match(c) {
			count++
		}
	}
	if count == 0 || (count == len(candidates) && !copyUniform) {
		return candidates, positions
	}
	selected := make([]frontier.Candidate, 0, count)
	mapped := make([]int, 0, count)
	for i, c := range candidates {
		if match(c) {
			selected = append(selected, c)
			at := i
			if len(positions) > 0 {
				at = positions[i]
			}
			mapped = append(mapped, at)
		}
	}
	return selected, mapped
}
