package protection

import (
	"crypto/sha256"
	"fmt"
	"time"
)

// RecordReview retains only location and rule metadata. Reviews never quarantine
// a site and never enter the destructive cleanup state machine.
func (p *Policy) RecordReview(raw string, a Assessment, crawl, run string) error {
	location, e := NormalizeDestination(raw)
	if e != nil {
		return e
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	id := fmt.Sprintf("review-%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%s:%d:%s", crawl, run, location, a.RuleID, a.RuleVersion, p.rulesDigestLocked()))))
	for _, i := range p.state.Incidents {
		if i.ID == id {
			return nil
		}
	}
	p.state.Incidents = append(p.state.Incidents, Incident{ID: id, SourceName: "Context requires review", SourceVersion: fmt.Sprint(a.RuleVersion), CrawlID: crawl, RunID: run, URL: location, RuleID: a.RuleID, Kind: "review", Created: time.Now().UTC(), State: "review", Targets: []Target{}, Progress: map[string]string{"assessment": a.Source}})
	return p.persistLocked()
}
