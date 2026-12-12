package frontiercodec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

// LegacyRepeatedCoverage describes only the retained window, not historical
// records that the old detector no longer retained. It never loads page bodies.
func LegacyRepeatedCoverage(ctx context.Context, state repetition.FamilyState) (observations, unavailable int64, err error) {
	for _, entry := range state.Evidence {
		if !strings.HasPrefix(entry.Event, legacyObservationPrefix) {
			continue
		}
		if e := ctx.Err(); e != nil {
			return 0, 0, e
		}
		observation, e := readRepeatedOwnerObservation(ctx, nil, state.ID, state, entry)
		if e != nil {
			return 0, 0, e
		}
		observations++
		if observation.Unavailable {
			unavailable++
		}
	}
	return
}

const legacyObservationPrefix = "legacy:"

type legacyObservationStamp struct {
	Version             int `json:"version"`
	Site, URI, Event    string
	Timestamp, QueuedAt int64
}

// Legacy observations retain their identity and timing, but the old family
// window did not retain an individual page profile. This self-contained marker
// preserves that distinction without manufacturing text/destination hashes.
func legacyObservationReference(canonical string, o repetition.Observation) (string, error) {
	stamp := legacyObservationStamp{1, canonical, o.URI, o.Event, o.Timestamp, o.QueuedAt}
	raw, e := json.Marshal(stamp)
	if e != nil {
		return "", e
	}
	encoded := legacyObservationPrefix + base64.RawURLEncoding.EncodeToString(raw)
	if len(encoded) > 16<<10 {
		return "", errors.New("legacy observation identity exceeds metadata bound")
	}
	return encoded, nil
}
func legacyObservationProfile(reference string) (repetition.Profile, error) {
	if !strings.HasPrefix(reference, legacyObservationPrefix) || len(reference) > 16<<10 {
		return repetition.Profile{}, errors.New("invalid legacy observation reference")
	}
	raw, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(reference, legacyObservationPrefix))
	if e != nil {
		return repetition.Profile{}, e
	}
	var stamp legacyObservationStamp
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if e = decoder.Decode(&stamp); e != nil {
		return repetition.Profile{}, e
	}
	canonical, _ := json.Marshal(stamp)
	if !bytes.Equal(raw, canonical) || stamp.Version != 1 || stamp.URI == "" || site.Key(stamp.URI) != stamp.Site {
		return repetition.Profile{}, errors.New("legacy observation ownership mismatch")
	}
	return repetition.Profile{URI: stamp.URI, Site: stamp.Site, Event: stamp.Event, Timestamp: stamp.Timestamp, QueuedAt: stamp.QueuedAt}, nil
}
func validRepeatedObservationCursor(cursor string) bool {
	if strings.HasPrefix(cursor, legacyObservationPrefix) {
		_, e := legacyObservationProfile(cursor)
		return e == nil
	}
	raw, e := hex.DecodeString(cursor)
	return e == nil && len(raw) == 32
}
