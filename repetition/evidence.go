package repetition

import (
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/types/message"
)

// StoredProfile is the exact bounded input to the existing family detector.
// Similarity thresholds and observation windows are intentionally not embedded:
// they may be changed without recomputing these observations.
type StoredProfile struct {
	Success         bool    `json:"success"`
	HTTPCode        int     `json:"http_code"`
	URI             string  `json:"uri"`
	EffectiveURI    string  `json:"effective_uri"`
	Version         int     `json:"version"`
	MaxTextKiB      int     `json:"max_text_kib"`
	MaxDestinations int     `json:"max_destinations"`
	Profile         Profile `json:"profile"`
	Reason          string  `json:"reason,omitempty"`
}

func PrepareEvidence(c message.CompositeAnalysis, links []string, settings Settings) (json.RawMessage, error) {
	c.AnalysisEvidence = nil
	profile, reason := Build(c, links, settings)
	return json.Marshal(StoredProfile{Success: c.Success, HTTPCode: c.HTTPCode, URI: c.URI, EffectiveURI: c.EffectiveURI, Version: ProfileVersion, MaxTextKiB: settings.MaxTextKiB, MaxDestinations: settings.MaxDestinations, Profile: profile, Reason: reason})
}
func ReplayEvidence(c message.CompositeAnalysis, settings Settings) (Profile, string, error) {
	if c.AnalysisEvidence == nil || (c.AnalysisEvidence.Version != 1 && c.AnalysisEvidence.Version != 2) {
		return Profile{}, "", fmt.Errorf("analysis evidence version unavailable")
	}
	var stored StoredProfile
	if e := json.Unmarshal(c.AnalysisEvidence.Repeated, &stored); e != nil {
		return Profile{}, "", e
	}
	if stored.Version != ProfileVersion || stored.MaxTextKiB != settings.MaxTextKiB || stored.MaxDestinations != settings.MaxDestinations {
		return Profile{}, "", fmt.Errorf("repeated-page evidence settings unavailable")
	}
	if stored.URI != c.URI || stored.EffectiveURI != c.EffectiveURI || stored.Success != c.Success || stored.HTTPCode != c.HTTPCode || stored.Profile.Event != string(c.RequestID) || stored.Profile.Timestamp != c.Timestamp || stored.Profile.QueuedAt != c.QueuedAt {
		return Profile{}, "", fmt.Errorf("analysis evidence location mismatch")
	}
	return stored.Profile, stored.Reason, nil
}
