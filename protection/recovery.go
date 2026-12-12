package protection

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/site"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type RecoveryCopy struct {
	ID             string    `json:"id"`
	Host           string    `json:"host"`
	Path           string    `json:"path"`
	Format         string    `json:"format"`
	SHA256         string    `json:"sha256"`
	VerifiedPolicy string    `json:"verified_policy,omitempty"`
	VerifiedAt     time.Time `json:"verified_at"`
	Removed        bool      `json:"removed"`
}
type RecoveryProof struct {
	Before  string `json:"before"`
	After   string `json:"after"`
	Policy  string `json:"policy"`
	Matches int64  `json:"matches"`
	Unknown int64  `json:"unknown"`
	Removed bool   `json:"removed"`
}
type RecoveryPolicy struct {
	Format  int      `json:"format"`
	Digest  string   `json:"digest"`
	Entries []Entry  `json:"entries"`
	Targets []Target `json:"targets"`
}

func (p *Policy) recoveryPolicyLocked() RecoveryPolicy {
	r := RecoveryPolicy{Format: 1, Entries: []Entry{}, Targets: []Target{}}
	for _, l := range p.state.Lists {
		if l.Enabled && !l.Updated.IsZero() {
			r.Entries = append(r.Entries, l.Entries...)
		}
	}
	sites := map[string]bool{}
	for _, i := range p.state.Incidents {
		if i.Kind == "restricted" {
			for _, t := range i.Targets {
				sites[t.Site] = true
			}
		}
	}
	for site := range sites {
		r.Targets = append(r.Targets, Target{Site: site})
	}
	sort.Slice(r.Entries, func(i, j int) bool {
		if r.Entries[i].Domain != r.Entries[j].Domain {
			return r.Entries[i].Domain
		}
		return r.Entries[i].Value < r.Entries[j].Value
	})
	sort.Slice(r.Targets, func(i, j int) bool { return r.Targets[i].Site < r.Targets[j].Site })
	raw, _ := json.Marshal(r)
	sum := sha256.Sum256(raw)
	r.Digest = fmt.Sprintf("%x", sum)
	return r
}
func (p *Policy) RecoveryPolicy() RecoveryPolicy {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.recoveryPolicyLocked()
}

// DestinationDigest changes with enforced destinations, not cleanup progress,
// recovery-copy status, or contextual-rule edits.
type destinationDigestMemo struct {
	index *policyIndex
	value string
}

func (p *Policy) DestinationDigest() string {
	if p == nil {
		return ""
	}
	// Bind the memo to the published immutable index. A writer may prepare
	// recovery metadata before publishing enforcement; that intermediate
	// digest must not be mistaken for the currently published generation.
	if memo := p.destinationMemo.Load(); memo != nil && memo.index == p.current.Load() {
		return memo.value
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.destinationDigestLocked()
}
func (p *Policy) destinationDigestLocked() string {
	var digest string
	if cached := p.recoveryDigest.Load(); cached != nil && cached.(string) != "" {
		digest = cached.(string)
	} else {
		digest = p.recoveryPolicyLocked().Digest
		p.recoveryDigest.Store(digest)
	}
	index := p.current.Load()
	if memo := p.destinationMemo.Load(); memo == nil || memo.index != index || memo.value != digest {
		p.destinationMemo.Store(&destinationDigestMemo{index: index, value: digest})
	}
	return digest
}

func (p *Policy) HasDestinationBlocks() bool {
	if p == nil {
		return false
	}
	index := p.current.Load()
	return index == nil || len(index.domains)+len(index.urls)+len(index.quarantines) != 0
}

// DestinationHostFilter captures the immutable destination index without
// copying a potentially large feed. URL-only entries retain URL-level scope.
func (p *Policy) DestinationHostFilter() (string, func(string) bool) {
	if p == nil {
		return "", nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	index := p.current.Load()
	digest := p.destinationDigestLocked()
	return digest, func(host string) bool {
		if index == nil || index.unavailable {
			return true
		}
		if index.quarantines[site.Key(host)] != "" {
			return true
		}
		for h := strings.TrimSuffix(strings.ToLower(host), "."); h != ""; {
			if len(index.domains[h]) > 0 {
				return true
			}
			at := strings.IndexByte(h, '.')
			if at < 0 {
				break
			}
			h = h[at+1:]
		}
		return false
	}
}

// GuardDestinationDigest fences a short snapshot publication against policy
// activation. Expensive graph generation runs outside the policy lock.
func (p *Policy) GuardDestinationDigest(digest string, publish func() error) error {
	if p == nil {
		return publish()
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.storeError != nil {
		return ErrUnavailable
	}
	if p.destinationDigestLocked() != digest {
		return ErrChanged
	}
	return publish()
}
func (p *Policy) pendingRecoveryLocked() int {
	if len(p.state.RecoveryCopies) == 0 {
		return 0
	}
	hash := ""
	if cached := p.recoveryDigest.Load(); cached != nil {
		hash = cached.(string)
	}
	if hash == "" {
		hash = p.recoveryPolicyLocked().Digest
		p.recoveryDigest.Store(hash)
	}
	n := 0
	for _, copy := range p.state.RecoveryCopies {
		if !copy.Removed && copy.VerifiedPolicy != hash {
			n++
		}
	}
	return n
}
func (p *Policy) PendingRecoveryCopies() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pendingRecoveryLocked()
}
func validSHA(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
func (p *Policy) RegisterRecovery(revision uint64, copy RecoveryCopy) error {
	if copy.ID == "" || copy.Host == "" || !filepath.IsAbs(copy.Path) || !validSHA(copy.SHA256) {
		return fmt.Errorf("copy ID, host, absolute path, and SHA256 required")
	}
	switch copy.Format {
	case "jsonl", "report-sqlite", "frontier", "tar", "sqlite-gzip", "directory":
	default:
		return fmt.Errorf("unsupported recovery copy format")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if revision != p.state.Revision {
		return fmt.Errorf("protection revision conflict")
	}
	old := p.state
	old.RecoveryCopies = append([]RecoveryCopy{}, p.state.RecoveryCopies...)
	p.state.RecoveryCopies = append([]RecoveryCopy{}, p.state.RecoveryCopies...)
	copy.VerifiedPolicy = ""
	copy.VerifiedAt = time.Time{}
	copy.Removed = false
	found := false
	for i, r := range p.state.RecoveryCopies {
		if r.ID == copy.ID {
			p.state.RecoveryCopies[i] = copy
			found = true
		}
	}
	if !found {
		p.state.RecoveryCopies = append(p.state.RecoveryCopies, copy)
	}
	p.state.Revision++
	p.state.RulesVersion = 2
	p.state.Incidents = append([]Incident{}, p.state.Incidents...)
	for i, incident := range p.state.Incidents {
		if (incident.Kind == "restricted" || incident.Kind == "blocklist") && incident.State == "completed" {
			incident = copyIncident(incident, 0, len(incident.Targets))
			incident.State = "waiting_for_recovery"
			incident.Progress["recovery_copies"] = "pending"
			p.state.Incidents[i] = incident
		}
	}
	if e := p.persistLocked(); e != nil {
		p.state = old
		return e
	}
	return nil
}
func (p *Policy) VerifyRecovery(revision uint64, id string, proof RecoveryProof) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if revision != p.state.Revision {
		return fmt.Errorf("protection revision conflict")
	}
	if proof.Unknown != 0 || proof.Matches != 0 || proof.Policy != p.recoveryPolicyLocked().Digest || (!proof.Removed && !validSHA(proof.After)) {
		return fmt.Errorf("recovery verification is incomplete or uses a different policy")
	}
	old := p.state
	p.state.RecoveryCopies = append([]RecoveryCopy{}, p.state.RecoveryCopies...)
	found := false
	for i, copy := range p.state.RecoveryCopies {
		if copy.ID != id {
			continue
		}
		found = true
		if proof.Before != copy.SHA256 {
			return fmt.Errorf("recovery copy source digest changed")
		}
		copy.SHA256 = proof.After
		copy.VerifiedPolicy = proof.Policy
		copy.VerifiedAt = time.Now().UTC()
		copy.Removed = proof.Removed
		p.state.RecoveryCopies[i] = copy
	}
	if !found {
		return fmt.Errorf("recovery copy not found")
	}
	p.state.Revision++
	p.state.Incidents = append([]Incident{}, p.state.Incidents...)
	if p.pendingRecoveryLocked() == 0 {
		for i, incident := range p.state.Incidents {
			if incident.State == "waiting_for_recovery" {
				incident = copyIncident(incident, 0, len(incident.Targets))
				incident.State = "completed"
				incident.Progress["recovery_copies"] = "operator_verified"
				p.state.Incidents[i] = incident
			}
		}
	}
	if e := p.persistLocked(); e != nil {
		p.state = old
		return e
	}
	return nil
}

func (r RecoveryPolicy) Validate() error {
	if r.Format != 1 || !validSHA(r.Digest) {
		return fmt.Errorf("unsupported recovery policy")
	}
	want := r.Digest
	r.Digest = ""
	raw, e := json.Marshal(r)
	if e != nil {
		return e
	}
	sum := sha256.Sum256(raw)
	if fmt.Sprintf("%x", sum) != want {
		return fmt.Errorf("recovery policy digest mismatch")
	}
	return nil
}

func (p *Policy) RecoveryStatus() map[string]interface{} {
	p.mu.RLock()
	defer p.mu.RUnlock()
	pending := p.pendingRecoveryLocked()
	digest := ""
	if value := p.recoveryDigest.Load(); value != nil {
		digest = value.(string)
	}
	return map[string]interface{}{"digest": digest, "pending": pending}
}
