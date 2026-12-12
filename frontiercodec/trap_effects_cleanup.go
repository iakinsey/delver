package frontiercodec

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/site"
)

// This outbox is durable delivery state, not a disposable detector cache. Keep
// unrelated assessments and their completion flags when one target is purged.
func cleanTrapOwnerEffects(raw []byte, match func(string) bool) ([]byte, error) {
	var effects TrapOwnerEffects
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&effects); err != nil {
		return nil, err
	}
	if len(effects.Decisions) > 16 {
		return nil, errors.New("trap effect cleanup exceeds chunk bound")
	}
	cleaned := TrapOwnerEffects{}
	for _, entry := range effects.Decisions {
		if entry.URI == "" || entry.URI != site.HTTPURL(entry.Decision.Site) {
			return nil, errors.New("trap effect cleanup lacks exact target identity")
		}
		if match(entry.URI) {
			continue
		}
		cleaned.Decisions = append(cleaned.Decisions, entry)
		cleaned.Locations = append(cleaned.Locations, entry.URI)
	}
	if len(cleaned.Decisions) == 0 {
		return nil, nil
	}
	return json.Marshal(cleaned)
}
