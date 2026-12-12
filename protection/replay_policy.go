package protection

import (
	"fmt"
	"os"
	"reflect"
	"time"
)

// CreateReplayPolicy initializes a new isolated policy database. It imports
// enforcement, not production cleanup jobs or recovery-copy ownership. The
// destination must not exist; this cannot update a running workspace policy.
func CreateReplayPolicy(path string, configuration State, destinations RecoveryPolicy) (err error) {
	if err = destinations.Validate(); err != nil {
		return err
	}
	if configuration.RulesVersion != 2 {
		return fmt.Errorf("unsupported captured rule schema")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	p, err := Open(path)
	if err != nil {
		return err
	}
	defer func() {
		if e := p.Close(); err == nil {
			err = e
		}
	}()
	lists := []List{}
	if len(destinations.Entries) > 0 {
		lists = append(lists, List{ID: "captured-enforcement", Name: "Captured enforcement", Enabled: true, Refresh: "6h", Updated: time.Now().UTC(), Entries: destinations.Entries})
	}
	if err = p.Update(p.Configuration().Revision, lists, configuration.Rules); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if configuration.InspectionMiB < 1 {
		return fmt.Errorf("captured inspection budget required")
	}
	p.state.InspectionMiB = configuration.InspectionMiB
	// These are pre-existing source quarantines, not detections by the replay.
	p.state.Incidents = []Incident{{ID: "captured-quarantines", Kind: "restricted", SourceName: "Captured quarantine policy", SourceVersion: destinations.Digest, State: "completed", Targets: append([]Target(nil), destinations.Targets...), Progress: map[string]string{"scope": "imported enforcement only; no production cleanup ownership"}}}
	if err = p.persistLocked(); err != nil {
		return err
	}
	p.reindexLocked()
	if p.recoveryPolicyLocked().Digest != destinations.Digest {
		return fmt.Errorf("captured enforcement digest mismatch")
	}
	return nil
}

// RefreshReplayDestinations advances only an isolated imported policy. Original
// workspace incidents do not have this identity. Independently detected replay
// incidents and pending-copy records remain intact; physical cleanup is not
// reported complete by this operation.
func (p *Policy) RefreshReplayDestinations(destinations RecoveryPolicy) error {
	if err := destinations.Validate(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	index := -1
	for i, incident := range p.state.Incidents {
		if incident.ID == "captured-quarantines" {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("not an isolated imported policy")
	}
	current := p.recoveryPolicyLocked()
	if !reflect.DeepEqual(current.Entries, destinations.Entries) {
		return fmt.Errorf("replay feed entries changed; prepare a new isolated policy")
	}
	incoming := map[string]bool{}
	for _, target := range destinations.Targets {
		incoming[target.Site] = true
	}
	for _, target := range p.state.Incidents[index].Targets {
		if !incoming[target.Site] {
			return fmt.Errorf("replay refresh cannot remove quarantines")
		}
	}
	old := p.state.Incidents[index]
	oldRevision := p.state.Revision
	p.state.Incidents[index].Targets = append([]Target(nil), destinations.Targets...)
	p.state.Incidents[index].SourceVersion = destinations.Digest
	p.state.Incidents[index].State = "waiting_for_recovery"
	p.state.Revision++
	if err := p.persistLocked(); err != nil {
		p.state.Incidents[index] = old
		p.state.Revision = oldRevision
		return err
	}
	p.reindexQuarantinesLocked()
	p.cancelLocked()
	return nil
}
