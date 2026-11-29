package content

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
)

// Document describes the existing queue encodings: one message, an output
// receipt array, or a crawl-queue record containing Message. Unknown encodings
// fail rather than being reported clean. The returned rewrite is in memory only.
func Document(raw []byte, settings repetition.Settings, p *protection.Policy, extraFields ...string) ([]byte, []Comparison, error) {
	proofs := []Comparison{}
	clean, e := walkDocument(raw, extraFields, func(record []byte) ([]byte, error) {
		proof, e := Compare(record, settings, p, extraFields...)
		if e != nil {
			return nil, e
		}
		clean, e := RemoveVerified(record, proof, settings, p, extraFields...)
		if e != nil {
			return nil, e
		}
		proofs = append(proofs, proof)
		return bytes.TrimSpace(clean), nil
	})
	return clean, proofs, e
}
func walkDocument(raw []byte, extraFields []string, transform func([]byte) ([]byte, error)) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty stored queue document")
	}
	if trimmed[0] == '[' {
		var entries []json.RawMessage
		if e := Decode(raw, &entries); e != nil {
			return nil, e
		}
		for i, entry := range entries {
			clean, e := walkDocument(entry, extraFields, transform)
			if e != nil {
				return nil, e
			}
			entries[i] = clean
		}
		clean, e := json.Marshal(entries)
		return clean, e
	}
	var fields map[string]json.RawMessage
	if e := Decode(raw, &fields); e != nil {
		return nil, e
	}
	if fields == nil {
		return nil, fmt.Errorf("stored queue object required")
	}
	if kind, ok := fields["message_type"]; ok {
		var t types.MessageType
		if e := Decode(kind, &t); e != nil {
			return nil, e
		}
		switch t {
		case types.CompositeAnalysisType:
			return transform(raw)

		case types.FetcherRequestType, types.FetcherResponseType, types.TimerType, types.MetricType:
			// Non-analysis records have no declared text outputs. Reject unexpected
			// plaintext body fields instead of guessing which data is safe to remove.
			var m types.Message
			if e := Decode(raw, &m); e != nil {
				return nil, e
			}
			var payload map[string]json.RawMessage
			if e := Decode(m.Message, &payload); e != nil {
				return nil, e
			}
			for _, name := range append(append([]string{}, bodyFields...), extraFields...) {
				if _, exists := payload[name]; exists {
					return nil, fmt.Errorf("unexpected body field in non-analysis record")
				}
			}
			return raw, nil
		default:
			return nil, fmt.Errorf("unsupported stored message type %d", t)
		}
	}
	if nested, ok := fields["Message"]; ok {
		if _, hasState := fields["State"]; !hasState {
			return nil, fmt.Errorf("unknown nested queue encoding")
		}
		clean, e := walkDocument(nested, extraFields, transform)
		if e != nil {
			return nil, e
		}
		fields["Message"] = clean
		encoded, e := json.Marshal(fields)
		return encoded, e
	}
	return nil, fmt.Errorf("unsupported stored queue document")
}

func RewriteDocumentVerified(raw []byte, proofs []Comparison, settings repetition.Settings, p *protection.Policy, extraFields ...string) ([]byte, error) {
	index := 0
	clean, e := walkDocument(raw, extraFields, func(record []byte) ([]byte, error) {
		if index >= len(proofs) {
			return nil, fmt.Errorf("unprepared queue observation")
		}
		proof := proofs[index]
		index++
		if VerifyRemoved(record, proof, extraFields...) == nil {
			return record, nil
		}
		clean, e := RemoveVerified(record, proof, settings, p, extraFields...)
		return bytes.TrimSpace(clean), e
	})
	if e != nil {
		return nil, e
	}
	if index != len(proofs) {
		return nil, fmt.Errorf("queue observation missing")
	}
	return clean, nil
}
func VerifyDocumentRemoved(raw []byte, proofs []Comparison, extraFields ...string) error {
	index := 0
	_, e := walkDocument(raw, extraFields, func(record []byte) ([]byte, error) {
		if index >= len(proofs) {
			return nil, fmt.Errorf("unprepared queue observation")
		}
		proof := proofs[index]
		index++
		return record, VerifyRemoved(record, proof, extraFields...)
	})
	if e != nil {
		return e
	}
	if index != len(proofs) {
		return fmt.Errorf("queue observation missing")
	}
	return nil
}
