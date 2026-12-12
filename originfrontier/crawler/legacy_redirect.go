package crawler

import (
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// Only the retired analyzed inbox enables this repair. Older built-in
// extractors attached a final response's structure to its requested URL. Keep
// the actual structural fingerprint, and recompute link-derived measurements
// at the final location. Unknown attribution remains an error, not a guess.
func repairLegacyRedirect(raw []byte, analysis *message.CompositeAnalysis) error {
	if analysis.EffectiveURI == "" || analysis.EffectiveURI == analysis.URI || !analysis.Has(features.AdversarialField) {
		return nil
	}
	var wire struct {
		Features map[string]json.RawMessage `json:"features"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	var adversarial map[string]json.RawMessage
	if err := json.Unmarshal(wire.Features[features.AdversarialField], &adversarial); err != nil {
		return err
	}
	if len(adversarial["structure"]) == 0 || string(adversarial["structure"]) == "null" {
		return nil
	}
	var structure map[string]json.RawMessage
	if err := json.Unmarshal(adversarial["structure"], &structure); err != nil {
		return err
	}
	var uri, canonical string
	if err := json.Unmarshal(structure["uri"], &uri); err != nil {
		return err
	}
	if err := json.Unmarshal(structure["site"], &canonical); err != nil {
		return err
	}
	if uri == analysis.EffectiveURI && canonical == site.Key(uri) {
		return nil
	}
	if uri != analysis.URI || canonical != site.Key(analysis.URI) {
		return errors.New("legacy structure has unknown response attribution")
	}
	var links features.URIs
	if err := analysis.Load(features.UrlField, &links); err != nil {
		return err
	}
	corrected := trap.NewStructure().Observation(analysis.EffectiveURI, links)
	body, err := json.Marshal(corrected)
	if err != nil {
		return err
	}
	var replacement map[string]json.RawMessage
	if err = json.Unmarshal(body, &replacement); err != nil {
		return err
	}
	// Keep uint64 fingerprints as raw JSON; an interface{} round trip would
	// silently round their values through float64 during this migration.
	replacement["signature"], replacement["tokens"] = structure["signature"], structure["tokens"]
	adversarial["structure"], err = json.Marshal(replacement)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(adversarial)
	if err != nil {
		return err
	}
	analysis.Features[features.AdversarialField] = json.RawMessage(encoded)
	return nil
}
