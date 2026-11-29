package protection

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
)

const AssessmentVersion = 1

var ErrEvidenceUnavailable = errors.New("analysis evidence unavailable")

// StoredAssessment records what was actually checked, not a substitute for text
// under rules that were unknown at collection time.
type StoredAssessment struct {
	TitleSHA256    string     `json:"title_sha256"`
	TextSHA256     string     `json:"text_sha256,omitempty"`
	URI            string     `json:"uri"`
	Version        int        `json:"version"`
	RulesDigest    string     `json:"rules_digest"`
	State          string     `json:"state"`
	TextAvailable  bool       `json:"text_available"`
	TitleAvailable bool       `json:"title_available"`
	Assessment     Assessment `json:"assessment"`
}

func (p *Policy) PrepareAssessment(uri string, text []byte, title string, textAvailable bool) (json.RawMessage, error) {
	if p == nil {
		bodyDigest := ""
		if textAvailable {
			bodyDigest = fmt.Sprintf("%x", sha256.Sum256(text))
		}
		return json.Marshal(StoredAssessment{URI: uri, Version: AssessmentVersion, State: "unavailable", TextAvailable: textAvailable, TitleAvailable: title != "", TitleSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(title))), TextSHA256: bodyDigest})
	}
	// Observe a stable revision; never certify an assessment across a rule update.
	before := p.RulesDigest()
	a := p.Assess(uri, text, title)
	if before != p.RulesDigest() {
		return nil, fmt.Errorf("protection rules changed during assessment")
	}
	state := a.Disposition
	if state == "" {
		state = "checked_negative"
		if !textAvailable {
			state = "unavailable"
		}
	}
	bodyDigest := ""
	if textAvailable {
		bodyDigest = fmt.Sprintf("%x", sha256.Sum256(text))
	}
	return json.Marshal(StoredAssessment{TitleSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(title))), TextSHA256: bodyDigest, URI: uri, Version: AssessmentVersion, RulesDigest: before, State: state, TextAvailable: textAvailable, TitleAvailable: title != "", Assessment: a})
}
func (p *Policy) ReplayAssessment(uri string, raw json.RawMessage) (StoredAssessment, error) {
	var s StoredAssessment
	if e := json.Unmarshal(raw, &s); e != nil {
		return s, e
	}
	if p == nil || s.Version != AssessmentVersion || s.RulesDigest != p.RulesDigest() || s.State == "unavailable" {
		return s, fmt.Errorf("%w under selected protection rules", ErrEvidenceUnavailable)
	}
	if s.URI != uri {
		return s, fmt.Errorf("protection evidence location mismatch")
	}
	switch s.State {
	case "checked_negative", "block", "review":
	default:
		return s, fmt.Errorf("invalid assessment evidence state")
	}
	if s.State == "checked_negative" && s.Assessment.Disposition != "" || s.State != "checked_negative" && s.Assessment.Disposition != s.State {
		return s, fmt.Errorf("assessment evidence disposition mismatch")
	}
	return s, nil
}

// AssessmentSnapshot compiles an immutable captured rule set for offline
// comparison. It opens no database and cannot persist incidents or settings.
func AssessmentSnapshot(version int, rules []Rule) (*Policy, error) {
	if version < 1 || version > 2 {
		return nil, fmt.Errorf("unsupported protection rule version")
	}
	seen := map[string]bool{}
	for _, rule := range rules {
		if rule.ID == "" || seen[rule.ID] {
			return nil, fmt.Errorf("invalid snapshot rule identity")
		}
		seen[rule.ID] = true
		if e := validateContext(rule); e != nil {
			return nil, e
		}
		if version < 2 && (rule.Mode == "context" || len(rule.Exclusions) > 0) {
			return nil, fmt.Errorf("context rules require rule version 2")
		}
	}
	p := &Policy{state: State{RulesVersion: version, Rules: cloneRules(rules)}, writes: map[uint64]struct{}{}, writesChanged: make(chan struct{}), healthChanged: make(chan struct{}), memoryChanged: make(chan struct{})}
	p.reindexLocked()
	return p, nil
}
