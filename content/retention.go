// Package content prepares bounded analysis evidence before applying persistence
// policy. It owns no scheduler, database, or raw-page cache.
package content

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"io"
)

var bodyFields = []string{"text", "ngram", "ngrams", "body", "raw_text", "raw_html", "html", "excerpt", "excerpts", "snippet", "snippets", "description"}

func HasBody(c message.CompositeAnalysis) bool {
	for _, key := range append(append([]string{}, bodyFields...), func() []string {
		if c.AnalysisEvidence != nil {
			return c.AnalysisEvidence.BodyOutputs
		}
		return nil
	}()...) {
		if _, ok := c.Features[key]; ok {
			return true
		}
	}
	return false
}
func Prepare(c message.CompositeAnalysis, id string, settings repetition.Settings, policy *protection.Policy, retain bool, extraFields ...string) (message.CompositeAnalysis, error) {
	return prepare(c, id, settings, policy, retain, false, extraFields...)
}

// PrepareWithTraps adds versioned trap evidence only for explicitly enabled
// expanded detection. Existing custom pipelines keep their original work path.
func PrepareWithTraps(c message.CompositeAnalysis, id string, settings repetition.Settings, policy *protection.Policy, retain bool, traps *trap.Settings, extraFields ...string) (message.CompositeAnalysis, error) {
	enabled := traps != nil && traps.Enabled && traps.Expanded.Enabled
	return prepare(c, id, settings, policy, retain, enabled, extraFields...)
}
func prepare(c message.CompositeAnalysis, id string, settings repetition.Settings, policy *protection.Policy, retain bool, trapsEnabled bool, extraFields ...string) (message.CompositeAnalysis, error) {

	var declarationErr error
	extraFields, declarationErr = declaredBodyFields(c.AnalysisEvidence, extraFields)
	if declarationErr != nil {
		return c, declarationErr
	}
	if c.AnalysisEvidence != nil {
		normalized, e := normalizeEvidence(c.AnalysisEvidence)
		if e != nil {
			return c, e
		}
		c.AnalysisEvidence = normalized
		if len(normalized.Traps) > 0 {
			var observation trap.PageEvidence
			if err := json.Unmarshal(normalized.Traps, &observation); err != nil {
				return c, err
			}
			uri := c.EffectiveURI
			if uri == "" {
				uri = c.URI
			}
			if observation.URI != uri {
				return c, fmt.Errorf("trap evidence response location mismatch")
			}
		}
	}

	if c.AnalysisEvidence != nil {
		if text, hasText := c.Features[features.TextField].(string); hasText {
			uri := c.EffectiveURI
			if uri == "" {
				uri = c.URI
			}
			var stored protection.StoredAssessment
			if e := json.Unmarshal(c.AnalysisEvidence.Protection, &stored); e != nil {
				return c, e
			}
			title, _ := c.Features[features.TitleField].(string)
			_, _, profileErr := repetition.ReplayEvidence(c, settings)
			var assessmentErr error
			if policy != nil {
				_, assessmentErr = policy.ReplayAssessment(uri, c.AnalysisEvidence.Protection)
			}
			if profileErr != nil || assessmentErr != nil || stored.TextSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(text))) || stored.TitleSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(title))) {
				c.AnalysisEvidence = nil
			}
		}
	}

	if c.AnalysisEvidence == nil {
		if id == "" {
			id = string(c.RequestID)
		}
		if id == "" {
			raw, e := json.Marshal(c)
			if e != nil {
				return c, e
			}
			id = fmt.Sprintf("%x", sha256.Sum256(raw))
		}
		var links features.URIs
		c.LoadPermissive(features.UrlField, &links)
		repeated, e := repetition.PrepareEvidence(c, links, settings)
		if e != nil {
			return c, e
		}
		text, available := c.Features[features.TextField].(string)
		title, _ := c.Features[features.TitleField].(string)
		uri := c.EffectiveURI
		if uri == "" {
			uri = c.URI
		}
		assessment, e := policy.PrepareAssessment(uri, []byte(text), title, available)
		if e != nil {
			return c, e
		}
		c.AnalysisEvidence = &message.AnalysisEvidence{BodyOutputs: extraFields, Version: 1, DeliveryID: id, Repeated: repeated, Protection: assessment}
	}
	if trapsEnabled && len(c.AnalysisEvidence.Traps) == 0 {
		observation, e := TrapEvidence(c)
		if e != nil {
			return c, fmt.Errorf("prepare trap evidence: %w", e)
		}
		c.AnalysisEvidence.Version = 2
		c.AnalysisEvidence.Traps, e = json.Marshal(observation)
		if e != nil {
			return c, e
		}
	}
	c.AnalysisEvidence.BodyOutputs = extraFields
	if !retain {
		copied := make(map[string]interface{}, len(c.Features))
		for k, v := range c.Features {
			copied[k] = v
		}
		for _, k := range append(append([]string{}, bodyFields...), extraFields...) {
			delete(copied, k)
		}
		c.Features = copied
	}
	return c, nil
}
func Message(m types.Message, settings repetition.Settings, policy *protection.Policy, retain bool, extraFields ...string) (types.Message, error) {
	if m.MessageType != types.CompositeAnalysisType {
		return m, nil
	}
	// Inspect raw fields once. Already prepared records need neither decoding of
	// every feature value nor re-encoding of the evidence at each durable boundary.
	var fields map[string]json.RawMessage
	if e := Decode(m.Message, &fields); e != nil {
		return m, e
	}
	var header *message.AnalysisEvidence
	if raw, ok := fields["analysis_evidence"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		header = &message.AnalysisEvidence{}
		if e := strictEvidence(raw, header); e != nil {
			return m, e
		}
		if _, _, _, e := decodeEvidence(header); e != nil {
			return m, e
		}
	}
	var e error
	extraFields, e = declaredBodyFields(header, extraFields)
	if e != nil {
		return m, e
	}
	if header != nil {
		var features map[string]json.RawMessage
		if raw, ok := fields["features"]; ok {
			if e := Decode(raw, &features); e != nil {
				return m, e
			}
		}
		hasBody, clean := false, true
		for _, name := range append(append([]string{}, bodyFields...), extraFields...) {
			if _, ok := features[name]; ok {
				hasBody = true
				clean = false
			}
			if _, ok := fields[name]; ok {
				clean = false
			}
		}
		sameDeclarations := len(extraFields) == len(header.BodyOutputs)
		if sameDeclarations {
			for i, name := range extraFields {
				if name != header.BodyOutputs[i] {
					sameDeclarations = false
					break
				}
			}
		}
		if (policy == nil || !hasBody) && (retain || clean) && sameDeclarations {
			return m, nil
		}
	}
	var c message.CompositeAnalysis
	if e := Decode(m.Message, &c); e != nil {
		return m, e
	}
	c, e = Prepare(c, m.ID, settings, policy, retain, extraFields...)
	if e != nil {
		return m, e
	}
	fields["features"], e = json.Marshal(c.Features)
	if e != nil {
		return m, e
	}
	if !retain {
		for _, k := range append(append([]string{}, bodyFields...), extraFields...) {
			delete(fields, k)
		}
	}
	fields["analysis_evidence"], e = json.Marshal(c.AnalysisEvidence)
	if e != nil {
		return m, e
	}
	m.Message, e = json.Marshal(fields)
	return m, e
}

// Enforce applies a compatible recorded decision through the existing protection
// policy. An unknown future rule is unavailable, never a recorded negative.
func Enforce(c message.CompositeAnalysis, p *protection.Policy, crawl, run string, depth int) error {
	if p == nil || c.AnalysisEvidence == nil {
		return nil
	}
	uri := c.EffectiveURI
	if uri == "" {
		uri = c.URI
	}
	return enforceAssessment(uri, c.AnalysisEvidence.Protection, p, crawl, run, depth)
}

// EnforceMessage reads only enforcement metadata after Message has validated and
// prepared the record. Feature maps and similarity profiles are not needed to
// apply an assessment, and decoding them again copies every extracted value.
func EnforceMessage(m types.Message, p *protection.Policy, crawl, run string, depth int) error {
	if p == nil || m.MessageType != types.CompositeAnalysisType {
		return nil
	}
	var envelope struct {
		URI          string `json:"uri"`
		EffectiveURI string `json:"effective_uri"`
		Evidence     *struct {
			Protection json.RawMessage `json:"protection"`
		} `json:"analysis_evidence"`
	}
	// No interface-valued numbers are decoded here; opaque feature integers
	// remain in the original message rather than passing through float64.
	if e := json.Unmarshal(m.Message, &envelope); e != nil {
		return e
	}
	if envelope.Evidence == nil {
		return nil
	}
	uri := envelope.EffectiveURI
	if uri == "" {
		uri = envelope.URI
	}
	return enforceAssessment(uri, envelope.Evidence.Protection, p, crawl, run, depth)
}

func enforceAssessment(uri string, raw json.RawMessage, p *protection.Policy, crawl, run string, depth int) error {
	s, e := p.ReplayAssessment(uri, raw)
	if errors.Is(e, protection.ErrEvidenceUnavailable) {
		return nil
	}
	if e != nil {
		return e
	}
	switch s.Assessment.Disposition {
	case "block":
		_, e = p.Trigger(uri, s.Assessment.RuleID, crawl, run, depth)
		return e
	case "review":
		return p.RecordReview(uri, s.Assessment, crawl, run)
	}
	return nil
}

// Decode keeps unrelated custom numeric values exact through body removal.
func Decode(raw []byte, target interface{}) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if e := d.Decode(target); e != nil {
		return e
	}
	var trailing interface{}
	if e := d.Decode(&trailing); e != io.EOF {
		if e != nil {
			return e
		}
		return fmt.Errorf("multiple JSON values")
	}
	return nil
}

// Record preserves opaque envelope fields and pins pre-migration fallback IDs.
func Record(raw []byte, settings repetition.Settings, p *protection.Policy, retain bool, extraFields ...string) ([]byte, bool, error) {
	var m types.Message
	if e := Decode(raw, &m); e != nil {
		return nil, false, e
	}
	if m.MessageType != types.CompositeAnalysisType {
		return raw, false, nil
	}
	var original map[string]json.RawMessage
	if e := Decode(raw, &original); e != nil {
		return nil, false, e
	}
	if m.ID == "" {
		m.ID = fmt.Sprintf("%x", sha256.Sum256(raw))
		original["id"], _ = json.Marshal(m.ID)
	}
	clean, e := Message(m, settings, p, retain, extraFields...)
	if e != nil {
		return nil, false, e
	}
	original["message"] = clean.Message
	output, e := json.Marshal(original)
	if e != nil {
		return nil, false, e
	}
	output = append(output, '\n')
	return output, !bytes.Equal(raw, output), nil
}

// Assessment prefers compatible evidence. Retained legacy text remains usable
// when rules change; missing text never becomes a checked-negative body result.
func Assessment(c message.CompositeAnalysis, p *protection.Policy) (protection.Assessment, bool, error) {
	uri := c.EffectiveURI
	if uri == "" {
		uri = c.URI
	}
	if c.AnalysisEvidence != nil {
		if c.AnalysisEvidence.Version != 1 && c.AnalysisEvidence.Version != 2 {
			return protection.Assessment{}, false, fmt.Errorf("unsupported analysis evidence version")
		}
		s, e := p.ReplayAssessment(uri, c.AnalysisEvidence.Protection)
		if e == nil {
			return s.Assessment, s.TextAvailable, nil
		}
		if !errors.Is(e, protection.ErrEvidenceUnavailable) {
			return protection.Assessment{}, false, e
		}
	}
	text, available := c.Features[features.TextField].(string)
	title, _ := c.Features[features.TitleField].(string)
	return p.Assess(uri, []byte(text), title), available, nil
}
