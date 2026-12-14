package content

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
	"io"
	"sort"
)

func strictEvidence(raw []byte, target interface{}) error {
	if len(raw) > 256<<10 {
		return fmt.Errorf("analysis evidence exceeds bounded profile size")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if e := decoder.Decode(target); e != nil {
		return e
	}
	var tail interface{}
	if e := decoder.Decode(&tail); e != io.EOF {
		return fmt.Errorf("invalid trailing analysis evidence")
	}
	return nil
}
func decodeEvidence(evidence *message.AnalysisEvidence) (repetition.StoredProfile, protection.StoredAssessment, []string, error) {
	var profile repetition.StoredProfile
	var assessment protection.StoredAssessment
	if evidence == nil || (evidence.Version != 1 && evidence.Version != 2) {
		return profile, assessment, nil, fmt.Errorf("unsupported analysis evidence version")
	}
	if e := strictEvidence(evidence.Repeated, &profile); e != nil {
		return profile, assessment, nil, e
	}
	if e := strictEvidence(evidence.Protection, &assessment); e != nil {
		return profile, assessment, nil, e
	}
	fields, e := declaredBodyFields(nil, evidence.BodyOutputs)
	return profile, assessment, fields, e
}
func normalizeEvidence(evidence *message.AnalysisEvidence) (*message.AnalysisEvidence, error) {
	profile, assessment, fields, e := decodeEvidence(evidence)
	if e != nil {
		return nil, e
	}
	next := *evidence
	if len(evidence.Traps) > 0 {
		if evidence.Version < 2 {
			return nil, fmt.Errorf("trap evidence requires version 2")
		}
		var observation trap.PageEvidence
		if err := strictEvidence(evidence.Traps, &observation); err != nil {
			return nil, err
		}
		if err := observation.Validate(); err != nil {
			return nil, err
		}
		next.Traps, e = json.Marshal(observation)
		if e != nil {
			return nil, e
		}
	}
	next.BodyOutputs = fields
	next.Repeated, e = json.Marshal(profile)
	if e != nil {
		return nil, e
	}
	next.Protection, e = json.Marshal(assessment)
	if e != nil {
		return nil, e
	}
	return &next, nil
}
func canonicalRecord(raw []byte) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if e := Decode(raw, &envelope); e != nil {
		return nil, e
	}
	var fields map[string]json.RawMessage
	if e := Decode(envelope["message"], &fields); e != nil {
		return nil, e
	}
	var c message.CompositeAnalysis
	if e := Decode(envelope["message"], &c); e != nil {
		return nil, e
	}
	evidence, e := normalizeEvidence(c.AnalysisEvidence)
	if e != nil {
		return nil, e
	}
	fields["analysis_evidence"], e = json.Marshal(evidence)
	if e != nil {
		return nil, e
	}
	fields["features"], e = json.Marshal(c.Features)
	if e != nil {
		return nil, e
	}
	envelope["message"], e = json.Marshal(fields)
	if e != nil {
		return nil, e
	}
	return json.Marshal(envelope)
}

func declaredBodyFields(evidence *message.AnalysisEvidence, fields []string) ([]string, error) {
	all := append([]string{}, fields...)
	if evidence != nil {
		all = append(all, evidence.BodyOutputs...)
	}
	reserved := map[string]bool{}
	for _, name := range []string{"uri", "effective_uri", "request_id", "origin", "scope_root", "depth", "hops", "attempt", "queued_at", "failure_class", "retryable", "retry_after_ms", "bytes_received", "bytes_stored", "store_key", "content_md5", "elapsed_time_ms", "error", "http_code", "success", "timestamp", "header", "features", "extractor_errors", "analysis_evidence", "title", "url", "adversarial", "language", "country", "company_name", "sentiment"} {
		reserved[name] = true
	}
	seen := map[string]bool{}
	out := []string{}
	for _, name := range all {
		if name == "" || len(name) > 128 || reserved[name] {
			return nil, fmt.Errorf("body-output declaration conflicts with metadata or is invalid")
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) > 128 {
		return nil, fmt.Errorf("too many body-output declarations")
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}
func ValidateBodyOutputs(fields []string) error { _, e := declaredBodyFields(nil, fields); return e }
