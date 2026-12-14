package trap

import (
	"fmt"
	"math"
)

// SurveyBudget is owned and committed by the existing frontier shard. Credits
// count logical probe deliveries, not HTTP transport attempts. Reservations are
// durable before a worker permit is taken; replay uses the same delivery ID.
type SurveyBudget struct {
	Version          int             `json:"version"`
	Epoch            uint64          `json:"epoch"`
	Limit            int             `json:"limit"`
	Used             int             `json:"used"`
	Outstanding      map[string]bool `json:"outstanding,omitempty"`
	Completed        []string        `json:"completed,omitempty"`
	NoNew            int             `json:"no_new"`
	Characterization string          `json:"characterization"`
	Status           string          `json:"status"`
}

func (b SurveyBudget) Reserve(id string, limit int) (SurveyBudget, bool, error) {
	if id == "" || len(id) > 256 || limit < 1 || limit > MaximumSurveyBudget {
		return b, false, fmt.Errorf("bounded survey delivery and budget required")
	}
	if b.Version != 0 && b.Version != 1 {
		return b, false, fmt.Errorf("unsupported survey budget version")
	}
	if b.Outstanding[id] {
		return b, true, nil
	}
	for _, done := range b.Completed {
		if done == id {
			return b, true, nil
		}
	}
	if b.Status == "sample_complete" {
		return b, false, nil
	}
	if b.Status == "budget_exhausted" || b.Used >= limit {
		b.Status = "budget_exhausted"
		return b, false, nil
	}
	b.Version = 1
	b.Limit = limit
	b.Status = "sampling"
	b.Used++
	copy := map[string]bool{}
	for key, v := range b.Outstanding {
		copy[key] = v
	}
	copy[id] = true
	b.Outstanding = copy
	return b, true, nil
}
func (b SurveyBudget) Complete(id, characterization string, stopAfter int) (SurveyBudget, error) {
	if !b.Outstanding[id] {
		return b, nil
	}
	if stopAfter < 1 {
		return b, fmt.Errorf("positive characterization limit required")
	}
	copy := map[string]bool{}
	for key, v := range b.Outstanding {
		if key != id {
			copy[key] = v
		}
	}
	b.Outstanding = copy
	b.Completed = append(append([]string(nil), b.Completed...), id)
	// A budget has at most its configured number of unique logical deliveries.
	// These IDs are retired with the explicit budget epoch, never by time alone.
	if characterization != "" && characterization != b.Characterization {
		b.Characterization = characterization
		b.NoNew = 0
	} else {
		b.NoNew++
	}
	if b.NoNew >= stopAfter {
		b.Status = "sample_complete"
	} else if b.Used >= b.Limit {
		b.Status = "budget_exhausted"
	}
	return b, nil
}
func (b SurveyBudget) CancelReservation(id string) SurveyBudget {
	if !b.Outstanding[id] {
		return b
	}
	copy := map[string]bool{}
	for k, v := range b.Outstanding {
		if k != id {
			copy[k] = v
		}
	}
	b.Outstanding = copy
	b.Used--
	if b.Status == "budget_exhausted" && b.Used < b.Limit {
		b.Status = "sampling"
	}
	return b
}
func (b SurveyBudget) Reset(limit int) (SurveyBudget, error) {
	if len(b.Outstanding) > 0 {
		return b, fmt.Errorf("survey deliveries remain outstanding")
	}
	if limit < 1 || limit > MaximumSurveyBudget || b.Epoch == math.MaxUint64 {
		return b, fmt.Errorf("invalid survey epoch or limit")
	}
	return SurveyBudget{Version: 1, Epoch: b.Epoch + 1, Limit: limit}, nil
}

// SurveyInvestigation distributes exploration turns, rather than putting an
// entire investigation block before every exploration block.
func SurveyInvestigation(turn uint64, explorationPercent int) bool {
	before := turn % 100 * uint64(explorationPercent) / 100
	after := (turn%100 + 1) * uint64(explorationPercent) / 100
	return before == after
}
