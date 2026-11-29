package content

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// Comparison contains only identities, coverage and derived evidence. It never
// contains body text, excerpts or plaintext n-grams.
type Comparison struct {
	RecordID       string                    `json:"record_id"`
	InputSHA256    string                    `json:"input_sha256"`
	MetadataSHA256 string                    `json:"metadata_sha256"`
	DeliveryID     string                    `json:"delivery_id"`
	Evidence       *message.AnalysisEvidence `json:"evidence"`
	BodyAvailable  bool                      `json:"body_available"`
	RepeatedReason string                    `json:"repeated_reason,omitempty"`
	TextOutputs    int                       `json:"text_outputs"`
	NgramOutputs   int                       `json:"ngram_outputs"`
}

// Compare deliberately runs the original full-text algorithm independently of
// the evidence replay, including a JSON round trip. No policy side effects occur.
func Compare(raw []byte, settings repetition.Settings, p *protection.Policy, extraFields ...string) (Comparison, error) {
	proof := Comparison{InputSHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	if p == nil {
		return proof, fmt.Errorf("historical comparison requires a protection policy")
	}
	var m types.Message
	if err := Decode(raw, &m); err != nil {
		return proof, err
	}
	if m.MessageType != types.CompositeAnalysisType {
		return proof, fmt.Errorf("unsupported historical record type %q", m.MessageType)
	}
	var baseline message.CompositeAnalysis
	if err := Decode(m.Message, &baseline); err != nil {
		return proof, err
	}
	extraFields, err := declaredBodyFields(baseline.AnalysisEvidence, extraFields)
	if err != nil {
		return proof, err
	}
	// Retained plaintext is the baseline. Existing evidence must not mask a stale
	// or defective producer when validating a text-removal operation.
	_, proof.BodyAvailable = baseline.Features[features.TextField].(string)
	if proof.BodyAvailable {
		baseline.AnalysisEvidence = nil
	}
	var links features.URIs
	baseline.LoadPermissive(features.UrlField, &links)
	before, reason := repetition.Build(baseline, links, settings)
	beforeAssessment, beforeCoverage, err := Assessment(baseline, p)
	if err != nil {
		return proof, err
	}
	// Prepare from the baseline, while preserving unknown fields in the record.
	if proof.BodyAvailable {
		var fields map[string]json.RawMessage
		if err = Decode(m.Message, &fields); err != nil {
			return proof, err
		}
		delete(fields, "analysis_evidence")
		m.Message, err = json.Marshal(fields)
		if err != nil {
			return proof, err
		}
	}
	if m.ID == "" {
		m.ID = proof.InputSHA256
	}
	clean, err := Message(m, settings, p, false, extraFields...)
	if err != nil {
		return proof, err
	}
	var replay message.CompositeAnalysis
	if err = Decode(clean.Message, &replay); err != nil {
		return proof, err
	}
	after, replayReason := repetition.Build(replay, links, settings)
	afterAssessment, afterCoverage, err := Assessment(replay, p)
	if err != nil {
		return proof, err
	}
	if reason != replayReason || !reflect.DeepEqual(before, after) {
		return proof, fmt.Errorf("repeated-page evidence parity mismatch")
	}
	if beforeCoverage != afterCoverage || !reflect.DeepEqual(beforeAssessment, afterAssessment) {
		return proof, fmt.Errorf("protection evidence parity mismatch")
	}
	proof.RecordID = m.ID
	proof.DeliveryID = replay.AnalysisEvidence.DeliveryID
	proof.Evidence, err = normalizeEvidence(replay.AnalysisEvidence)
	if err != nil {
		return proof, err
	}
	proof.RepeatedReason = reason
	// The metadata digest covers the complete envelope and all non-body features,
	// including structure/trap observations, timestamps and custom integers.
	var original map[string]json.RawMessage
	if err = Decode(raw, &original); err != nil {
		return proof, err
	}
	original["id"], _ = json.Marshal(m.ID)
	original["message"] = clean.Message
	canonical, err := json.Marshal(original)
	if err != nil {
		return proof, err
	}
	canonical, err = canonicalRecord(canonical)
	if err != nil {
		return proof, err
	}
	proof.MetadataSHA256 = fmt.Sprintf("%x", sha256.Sum256(canonical))
	counted := map[string]bool{}
	for _, name := range append(append([]string{}, bodyFields...), extraFields...) {
		if counted[name] {
			continue
		}
		counted[name] = true
		if _, ok := baseline.Features[name]; ok {
			if name == "ngram" || name == "ngrams" {
				proof.NgramOutputs++
			} else {
				proof.TextOutputs++
			}
		}
	}
	return proof, nil
}

// RemoveVerified repeats comparison against the exact input before removal.
// A changed policy, record, algorithm or coverage cannot reuse an old proof.
func RemoveVerified(raw []byte, proof Comparison, settings repetition.Settings, p *protection.Policy, extraFields ...string) ([]byte, error) {
	actual, err := Compare(raw, settings, p, extraFields...)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(actual, proof) {
		return nil, fmt.Errorf("text-removal comparison changed; prepare again")
	}
	// Compare regenerated evidence independently of stale embedded evidence.
	var envelope map[string]json.RawMessage
	if err = Decode(raw, &envelope); err != nil {
		return nil, err
	}
	var c map[string]json.RawMessage
	if err = Decode(envelope["message"], &c); err != nil {
		return nil, err
	}
	c["analysis_evidence"], err = json.Marshal(proof.Evidence)
	if err != nil {
		return nil, err
	}
	envelope["message"], err = json.Marshal(c)
	if err != nil {
		return nil, err
	}
	envelope["id"], _ = json.Marshal(proof.RecordID)
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	clean, _, err := Record(encoded, settings, p, false, extraFields...)
	if err != nil {
		return nil, err
	}
	canonical, err := canonicalRecord(clean)
	if err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(canonical)) != proof.MetadataSHA256 {
		return nil, fmt.Errorf("metadata changed during text removal")
	}
	return append(canonical, '\n'), nil
}

// VerifyRemoved validates an already rewritten record after a crash between
// file replacement and its maintenance checkpoint. Order is checked by the
// caller against the original ordered receipts, including duplicate deliveries.
func VerifyRemoved(raw []byte, proof Comparison, extraFields ...string) error {
	var envelope map[string]json.RawMessage
	if e := Decode(raw, &envelope); e != nil {
		return e
	}
	var m types.Message
	if e := Decode(raw, &m); e != nil {
		return e
	}
	if m.ID != proof.RecordID || m.MessageType != types.CompositeAnalysisType {
		return fmt.Errorf("rewritten record identity mismatch")
	}
	var c message.CompositeAnalysis
	if e := Decode(m.Message, &c); e != nil {
		return e
	}
	evidence, normalizationErr := normalizeEvidence(c.AnalysisEvidence)
	if normalizationErr != nil {
		return normalizationErr
	}
	if !reflect.DeepEqual(evidence, proof.Evidence) {
		return fmt.Errorf("rewritten analysis evidence mismatch")
	}
	var fields map[string]json.RawMessage
	if e := Decode(m.Message, &fields); e != nil {
		return e
	}
	declared, e := declaredBodyFields(proof.Evidence, extraFields)
	if e != nil {
		return e
	}
	for _, name := range append(append([]string{}, bodyFields...), declared...) {
		if _, exists := c.Features[name]; exists {
			return fmt.Errorf("retained body output remains")
		}
		if _, exists := fields[name]; exists {
			return fmt.Errorf("retained body output remains")
		}
	}
	canonical, e := json.Marshal(fields)
	if e != nil {
		return e
	}
	envelope["message"] = canonical
	encoded, e := canonicalRecord(raw)
	if e != nil {
		return e
	}
	if fmt.Sprintf("%x", sha256.Sum256(encoded)) != proof.MetadataSHA256 {
		return fmt.Errorf("rewritten record metadata mismatch")
	}
	return nil
}
