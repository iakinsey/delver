package protection

import "fmt"

// RetryIncident requeues a failed shared cleanup atomically. Cancelled and
// completed members retain their state; each member keeps its original targets.
func (p *Policy) RetryIncident(id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	leader := ""
	for _, incident := range p.state.Incidents {
		if incident.ID == id && incident.State == "failed" {
			leader = incident.Progress["cleanup_leader"]
			if leader == "" {
				leader = id
			}
			break
		}
	}
	if leader == "" {
		return fmt.Errorf("failed incident not found")
	}
	before := p.state.Incidents
	p.state.Incidents = append([]Incident(nil), before...)
	for n, incident := range p.state.Incidents {
		if incident.State == "failed" && (incident.ID == id || incident.ID == leader || incident.Progress["cleanup_leader"] == leader) {
			incident.State, incident.Error = "pending", ""
			p.state.Incidents[n] = incident
		}
	}
	if err := p.persistLocked(); err != nil {
		p.state.Incidents = before
		return err
	}
	return nil
}
