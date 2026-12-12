package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

// PrepareLegacyRepeatedFamily retains the old window and its decisions. An old
// window has observation identities but not individual profiles; those entries
// remain explicitly unavailable for reassignment until stored analysis supplies
// a compatible profile. Its prototype is never substituted for a member page.
func PrepareLegacyRepeatedFamily(ctx context.Context, reader Reader, operation string, row frontier.ReplayDetectorRecord) ([]Mutation, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if reader == nil || operation == "" || !strings.HasPrefix(row.Key, "repeated/family/") {
		return nil, errors.New("pinned legacy family and operation required")
	}
	if e := frontier.ValidateReplayDetectorRecord(row.Key, row.Value); e != nil {
		return nil, e
	}
	var family repetition.FamilyState
	if e := json.Unmarshal(row.Value, &family); e != nil {
		return nil, e
	}
	if family.ID != strings.TrimPrefix(row.Key, "repeated/family/") || len(family.Prototype.Structure) != 64 || len(family.Evidence) > 1000 {
		return nil, errors.New("invalid bounded legacy family")
	}
	for n := range family.Evidence {
		event, e := legacyObservationReference(family.Evidence[n].Site, family.Evidence[n].Observation)
		if e != nil {
			return nil, e
		}
		family.Evidence[n].Event = event
	}
	buffer := newBufferedEngine(evidenceReaderEngine{reader})
	if _, e := (repeatedFramesStore{buffer}).applyOwner(ctx, row.Key, family, "", operation); e != nil {
		return nil, e
	}
	mode, e := json.Marshal(repeatedOwnerMode{Version: 1, Structure: family.Prototype.Structure})
	if e != nil {
		return nil, e
	}
	directory, e := json.Marshal(row.Key)
	if e != nil {
		return nil, e
	}
	changes := []Mutation{{Record: Record{familyDirectoryKey(row.Key), directory}}, {Record: Record{[]byte("native/repeated-event-mode/" + family.ID), mode}}}
	for _, band := range trap.BandPrefixes("native/repeated-event-band/", family.Prototype.Structure) {
		changes = append(changes, Mutation{Record: Record{append(band, family.ID...), []byte("true")}})
	}
	memberEpoch, _ := json.Marshal(family.Epoch)
	members := map[string]bool{}
	for _, observation := range family.Evidence {
		if !members[observation.Site] {
			members[observation.Site] = true
			changes = append(changes, Mutation{Record: Record{[]byte("repeated/member/" + family.ID + "/" + observation.Site), memberEpoch}})
		}
	}
	if e = buffer.Commit(ctx, changes); e != nil {
		return nil, e
	}
	rows := make([]Mutation, 0, len(buffer.writes))
	for _, change := range buffer.writes {
		rows = append(rows, change)
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].Key, rows[j].Key) < 0 })
	return rows, nil
}

func LegacyRepeatedSite(row frontier.ReplayDetectorRecord) (Record, error) {
	if !strings.HasPrefix(row.Key, "repeated/site/") {
		return Record{}, errors.New("legacy repeated site required")
	}
	if e := frontier.ValidateReplayDetectorRecord(row.Key, row.Value); e != nil {
		return Record{}, e
	}
	var state repetition.SiteState
	if e := json.Unmarshal(row.Value, &state); e != nil {
		return Record{}, e
	}
	for n := range state.Window {
		event, e := legacyObservationReference(state.Site, state.Window[n])
		if e != nil {
			return Record{}, e
		}
		state.Window[n].Event = event
	}
	raw, e := json.Marshal(state)
	return Record{[]byte(row.Key), raw}, e
}

// PrepareLegacyTrapFamily starts the event log from the exact retained
// checkpoint. Replaying old observations as new events would change novelty
// measurements and can repeat exclusion decisions, so conversion adds none.
func PrepareLegacyTrapFamily(ctx context.Context, row frontier.ReplayDetectorRecord) ([]Mutation, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	if !strings.HasPrefix(row.Key, "trap/family/") {
		return nil, errors.New("legacy trap family required")
	}
	if e := frontier.ValidateReplayDetectorRecord(row.Key, row.Value); e != nil {
		return nil, e
	}
	var family trap.Family
	if e := json.Unmarshal(row.Value, &family); e != nil {
		return nil, e
	}
	if row.Key != "trap/family/"+family.ID || len(family.Signature) != 64 || len(family.Observations) > 1000 {
		return nil, errors.New("invalid bounded legacy trap family")
	}
	checkpoint, e := json.Marshal(trapLogCheckpoint{Version: 1, Sequence: 1, Family: family})
	if e != nil {
		return nil, e
	}
	digest := familyHash(checkpoint)
	head, e := json.Marshal(familyHeader{Digest: digest, TrapLog: &trapLogHeader{Version: 1, Sequence: 1, Checkpoint: 1, Retired: 1, CheckpointDigest: digest, ID: family.ID, Signature: family.Signature}})
	if e != nil {
		return nil, e
	}
	mode, _ := json.Marshal(trapOwnerMode{Version: 1, Signature: family.Signature})
	directory, _ := json.Marshal(row.Key)
	rows := []Mutation{
		{Record: Record{trapLogKey(row.Key, "checkpoint"), checkpoint}},
		{Record: Record{[]byte(familyPrefix(row.Key) + "head"), head}},
		{Record: Record{familyDirectoryKey(row.Key), directory}},
		{Record: Record{[]byte("native/trap-owner-mode/" + family.ID), mode}},
	}
	for _, prefix := range trap.BandPrefixes("trap/band/", family.Signature) {
		rows = append(rows, Mutation{Record: Record{append(prefix, family.ID...), []byte("true")}})
	}
	return rows, nil
}
