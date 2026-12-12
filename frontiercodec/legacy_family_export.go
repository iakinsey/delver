package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/repetition"
	"strings"

	"github.com/iakinsey/delver/frontier"
)

// LegacyFamilyRecord reifies one pinned compact family through its existing
// codecs. Opaque event identities and window ordering remain unchanged. Physical
// layout and retirement records are not exposed to the legacy record reader.
func LegacyFamilyRecord(ctx context.Context, reader Reader, directory Record) (frontier.ReplayDetectorRecord, error) {
	if e := ctx.Err(); e != nil {
		return frontier.ReplayDetectorRecord{}, e
	}
	var key string
	if reader == nil || json.Unmarshal(directory.Value, &key) != nil || !evidenceFamily(key) || !bytes.Equal(directory.Key, familyDirectoryKey(key)) {
		return frontier.ReplayDetectorRecord{}, errors.New("valid pinned family directory required")
	}
	raw, _, e := (FamilyParts{evidenceReaderEngine{reader}}).Load(ctx, key)
	if e != nil {
		return frontier.ReplayDetectorRecord{}, e
	}
	if strings.HasPrefix(key, "repeated/family/") {
		var family repetition.FamilyState
		if e = json.Unmarshal(raw, &family); e != nil {
			return frontier.ReplayDetectorRecord{}, e
		}
		changed := false
		for n := range family.Evidence {
			if strings.HasPrefix(family.Evidence[n].Event, legacyObservationPrefix) {
				p, e := legacyObservationProfile(family.Evidence[n].Event)
				if e != nil {
					return frontier.ReplayDetectorRecord{}, e
				}
				if p.URI != family.Evidence[n].URI || p.Site != family.Evidence[n].Site || p.Timestamp != family.Evidence[n].Timestamp || p.QueuedAt != family.Evidence[n].QueuedAt {
					return frontier.ReplayDetectorRecord{}, errors.New("legacy family observation identity mismatch")
				}
				family.Evidence[n].Event = p.Event
				changed = true
			}
		}
		if changed {
			raw, e = json.Marshal(family)
			if e != nil {
				return frontier.ReplayDetectorRecord{}, e
			}
		}
	}
	if e = frontier.ValidateReplayDetectorRecord(key, raw); e != nil {
		return frontier.ReplayDetectorRecord{}, e
	}
	return frontier.ReplayDetectorRecord{Key: key, Value: raw}, nil
}

// LegacyRepeatedSiteRecord is the inverse of LegacyRepeatedSite. Native event
// references remain opaque; imported observations recover their original IDs.
func LegacyRepeatedSiteRecord(row Record) (frontier.ReplayDetectorRecord, error) {
	if !strings.HasPrefix(string(row.Key), "repeated/site/") {
		return frontier.ReplayDetectorRecord{}, errors.New("repeated site required")
	}
	var state repetition.SiteState
	if e := json.Unmarshal(row.Value, &state); e != nil {
		return frontier.ReplayDetectorRecord{}, e
	}
	for n := range state.Window {
		o := &state.Window[n]
		if !strings.HasPrefix(o.Event, legacyObservationPrefix) {
			continue
		}
		p, e := legacyObservationProfile(o.Event)
		if e != nil {
			return frontier.ReplayDetectorRecord{}, e
		}
		if p.Site != state.Site || p.URI != o.URI || p.Timestamp != o.Timestamp || p.QueuedAt != o.QueuedAt {
			return frontier.ReplayDetectorRecord{}, errors.New("legacy site observation identity mismatch")
		}
		o.Event = p.Event
	}
	raw, e := json.Marshal(state)
	if e == nil {
		e = frontier.ValidateReplayDetectorRecord(string(row.Key), raw)
	}
	return frontier.ReplayDetectorRecord{Key: string(row.Key), Value: raw}, e
}
