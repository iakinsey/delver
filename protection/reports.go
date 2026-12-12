package protection

import (
	"fmt"
	"github.com/iakinsey/delver/site"
	"strings"
)

func copyIncident(i Incident, offset, limit int) Incident {
	if i.Cleanup != nil {
		copy := *i.Cleanup
		i.Cleanup = &copy
	}
	i.Entries = nil
	i.TargetCount = len(i.Targets)
	if offset > len(i.Targets) {
		offset = len(i.Targets)
	}
	end := min(len(i.Targets), offset+limit)
	i.Targets = append([]Target{}, i.Targets[offset:end]...)
	progress := map[string]string{}
	for k, v := range i.Progress {
		progress[k] = v
	}
	i.Progress = progress
	return i
}
func (p *Policy) PublicSnapshot() State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s := p.state
	s.RecoveryCopies = append([]RecoveryCopy{}, s.RecoveryCopies...)
	if p.storeError != nil {
		s.Health = ErrUnavailable.Error()
	}
	s.Lists = append([]List{}, s.Lists...)
	for n := range s.Lists {
		s.Lists[n].EntryCount = len(s.Lists[n].Entries)
		s.Lists[n].Entries = nil
		s.Lists[n].Text = ""
	}
	s.Rules = cloneRules(s.Rules)
	s.Incidents = []Incident{}
	for n := len(p.state.Incidents) - 1; n >= 0 && len(s.Incidents) < 100; n-- {
		s.Incidents = append(s.Incidents, copyIncident(p.state.Incidents[n], 0, 0))
	}
	return s
}
func (p *Policy) Incident(id string, offset, limit int) (Incident, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if offset < 0 || limit < 1 {
		return Incident{}, fmt.Errorf("invalid incident page")
	}
	for _, i := range p.state.Incidents {
		if i.ID == id {
			return copyIncident(i, offset, limit), nil
		}
	}
	return Incident{}, fmt.Errorf("incident not found")
}
func (p *Policy) SearchIncidents(query string) []Incident {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := []Incident{}
	query = strings.ToLower(query)
	for n := len(p.state.Incidents) - 1; n >= 0 && len(out) < 100; n-- {
		i := p.state.Incidents[n]
		if strings.Contains(strings.ToLower(i.URL+" "+i.ID+" "+i.SourceName+" "+i.Kind+" "+i.RuleID+" "+i.State), query) {
			out = append(out, copyIncident(i, 0, 0))
		}
	}
	return out
}

func (p *Policy) HasUnfinished() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, i := range p.state.Incidents {
		if i.Kind != "review" && i.State != "completed" && i.State != "cancelled" && i.State != "waiting_for_recovery" {
			return true
		}
	}
	return false
}
func (p *Policy) Pending() []Incident {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := []Incident{}
	for _, i := range p.state.Incidents {
		if i.State == "pending" || i.State == "running" {
			v := copyIncident(i, 0, len(i.Targets))
			v.Entries = i.Entries
			out = append(out, v)
		}
	}
	return out
}
func (p *Policy) PrivateIncident(id string) (Incident, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, i := range p.state.Incidents {
		if i.ID == id {
			out := copyIncident(i, 0, len(i.Targets))
			out.Entries = i.Entries
			return out, nil
		}
	}
	return Incident{}, fmt.Errorf("incident not found")
}
func (p *Policy) Configuration() State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s := p.state
	s.RecoveryCopies = append([]RecoveryCopy{}, s.RecoveryCopies...)
	s.Incidents = nil
	s.Lists = append([]List{}, s.Lists...)
	s.Rules = cloneRules(s.Rules)
	return s
}

func (p *Policy) NeedsGraph(crawlID string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, i := range p.state.Incidents {
		if i.CrawlID == crawlID && i.Kind == "restricted" && i.Progress["targets"] != "captured" {
			return true
		}
	}
	return false
}

// CleanupFailure distinguishes operator-retry failures from work still running.
func (p *Policy) CleanupFailure() error {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.storeError != nil {
		return ErrUnavailable
	}
	for _, i := range p.state.Incidents {
		if i.State == "failed" {
			return fmt.Errorf("protection cleanup failed for incident %s; retry cleanup before resuming", i.ID)
		}
	}
	return nil
}

// PendingPropagationFor keeps raw incoming-link evidence available until its
// incident's target set is durable. It is used only by destructive report
// retirement, never by ordinary scheduling or admission.
func (p *Policy) PendingPropagationFor(host string) bool {
	if p == nil {
		return false
	}
	key := site.Key(host)
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.storeError != nil {
		return true
	}
	for _, i := range p.state.Incidents {
		if i.Kind == "restricted" && i.Depth > 0 && i.State != "cancelled" && i.State != "completed" && i.State != "waiting_for_recovery" && i.Progress["targets"] != "captured" && site.Key(i.URL) == key {
			return true
		}
	}
	return false
}
