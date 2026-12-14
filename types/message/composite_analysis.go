package message

import (
	"encoding/json"
	"fmt"
)

type CompositeAnalysis struct {
	FetcherResponse
	AnalysisEvidence *AnalysisEvidence `json:"analysis_evidence,omitempty"`

	ExtractorErrors map[string]string      `json:"extractor_errors,omitempty"`
	Features        map[string]interface{} `json:"features"`
}

// AnalysisEvidence contains bounded derived observations, never page text or
// plaintext n-grams. Subsystem payloads own their compatibility versions.
type AnalysisEvidence struct {
	BodyOutputs []string        `json:"body_outputs,omitempty"`
	Version     int             `json:"version"`
	DeliveryID  string          `json:"delivery_id"`
	Repeated    json.RawMessage `json:"repeated"`
	Protection  json.RawMessage `json:"protection"`
	Traps       json.RawMessage `json:"traps,omitempty"`
}

func (s *CompositeAnalysis) Has(key string) bool {
	_, ok := s.Features[key]

	return ok
}

func (s *CompositeAnalysis) Load(key string, val interface{}) error {
	feature, ok := s.Features[key]
	if !ok {
		return fmt.Errorf("feature of key %s does not exist", key)
	}
	data, err := json.Marshal(feature)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, val)
}
func (s *CompositeAnalysis) LoadPermissive(key string, val interface{}) bool {
	return s.Load(key, val) == nil
}
