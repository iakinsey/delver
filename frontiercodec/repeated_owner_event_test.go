package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

func repeatedOwnerProfile(host string, at int64) repetition.Profile {
	sig := make(trap.HashVector, 64)
	for i := range sig {
		sig[i] = uint64(i + 1)
	}
	return repetition.Profile{URI: "https://" + host + "/page", Site: host, Event: "request-reused", Timestamp: at, Structure: sig, Text: trap.HashVector{1, 2, 3, 4, 5, 6, ^uint64(0)}, Destinations: repetition.DestinationVector{1, 2, 3}}
}

func applyOwnerRows(reader codecScopeReader, rows []Mutation) {
	for _, row := range rows {
		if row.Delete {
			delete(reader, string(row.Key))
		} else {
			reader[string(row.Key)] = bytes.Clone(row.Value)
		}
	}
}

func TestRepeatedOwnerEventWindowReplayAndPurge(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	settings.SiteWindow = 3
	settings.FamilyWindow = 6
	profile := repeatedOwnerProfile("site-0.test", 1)
	fid := repetition.ProfileFamilyID(profile)
	var last RepeatedOwnerEvent
	for i := 0; i < 12; i++ {
		p := repeatedOwnerProfile(fmt.Sprintf("site-%d.test", i%3), int64(i+1))
		event := RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: fid, Settings: settings, Profile: p}
		transition, err := PrepareRepeatedOwnerEvent(ctx, reader, event)
		if err != nil {
			t.Fatal(i, err)
		}
		if transition.Replay || len(transition.Mutations) > 128 {
			t.Fatal("invalid bounded transition", i)
		}
		newObservations := 0
		for _, row := range transition.Mutations {
			if strings.Contains(string(row.Key), "/observation/") && !row.Delete {
				newObservations++
			}
		}
		if newObservations != 1 {
			t.Fatal("rewrote old observation blobs", newObservations)
		}
		applyOwnerRows(reader, transition.Mutations)
		replay, err := PrepareRepeatedOwnerEvent(ctx, reader, event)
		if err != nil || !replay.Replay || len(replay.Mutations) != 0 {
			t.Fatal("replay changed family", err)
		}
		if i >= 2 && (!transition.State.Confirmed || transition.State.SupportSites != 3 || transition.State.Sites != 3) {
			t.Fatal("independent sites did not confirm", i, transition.State.Family)
		}
		last = event
	}
	changed := last
	changed.Profile.Timestamp++
	if _, err := PrepareRepeatedOwnerEvent(ctx, reader, changed); err == nil {
		t.Fatal("changed delivery replay accepted")
	}
	key := "repeated/family/" + fid
	prefix := familyPrefix(key)
	observations, err := reader.Scan(ctx, []byte(prefix+"observation/"), nil, 128)
	if err != nil || len(observations) != settings.FamilyWindow {
		t.Fatal("evicted observation storage was retained", len(observations), err)
	}
	for _, row := range observations {
		var observation repeatedOwnerObservation
		if err := json.Unmarshal(row.Value, &observation); err != nil || len(observation.Profile.Text) == 0 || observation.Profile.Text[len(observation.Profile.Text)-1] != ^uint64(0) {
			t.Fatal("fingerprint integer changed", err)
		}
	}
	_, digest, err := (repeatedFramesStore{evidenceCodecReader{reader}}).Load(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	target, err := PrepareCompactFamilyRemovalTarget(ctx, reader, key, digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, target.Mutations)
	for {
		pass, err := PrepareCompactFamilyRemovalPass(ctx, reader, target.JobKey)
		if err != nil {
			t.Fatal(err)
		}
		applyOwnerRows(reader, pass.Mutations)
		if pass.Complete {
			break
		}
	}
	for _, band := range trap.BandPrefixes("native/repeated-event-band/", profile.Structure) {
		rows, err := reader.Scan(ctx, band, nil, 1)
		if err != nil || len(rows) != 0 {
			t.Fatal("deleted family left lookup entries", err)
		}
	}
	if rows, err := reader.Scan(ctx, []byte(prefix), nil, 1); err != nil || len(rows) != 0 {
		t.Fatal("deleted family left fingerprints", err)
	}
	// Receipts for unrelated sources cannot recreate a purged family.
	replay, err := PrepareRepeatedOwnerEvent(ctx, reader, last)
	if err != nil || !replay.Replay || len(replay.Mutations) != 0 || replay.State.ID != "" {
		t.Fatal("old event resurrected a purged family", err)
	}
}

func TestRepeatedOwnerEventRejectsUnrelatedProfilesAndLegacyState(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("first.test", 1)
	fid := repetition.ProfileFamilyID(p)
	event := RepeatedOwnerEvent{Identity: "first", FamilyID: fid, Settings: settings, Profile: p}
	transition, err := PrepareRepeatedOwnerEvent(ctx, reader, event)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, transition.Mutations)
	event.Identity = "different-content"
	event.Profile = repeatedOwnerProfile("second.test", 2)
	event.Profile.Text = trap.HashVector{81, 82, 83, 84, 85, 86}
	if _, err := PrepareRepeatedOwnerEvent(ctx, reader, event); !errors.Is(err, ErrRepeatedEventMismatch) {
		t.Fatal("unrelated content joined family", err)
	}
	delete(reader, "native/repeated-event-mode/"+fid)
	if _, err := PrepareRepeatedOwnerEvent(ctx, reader, event); !errors.Is(err, ErrRepeatedEventMigration) {
		t.Fatal("legacy state was implicitly converted", err)
	}
	if _, err := PrepareRepeatedOwnerEvent(ctx, nil, event); err == nil {
		t.Fatal("missing owner view accepted")
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := PrepareRepeatedOwnerEvent(ctx, reader, event); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled event accepted", err)
	}
}

func TestRepeatedOwnerEventSourceScopedIdentitiesAndEpochReset(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("first.test", 1)
	fid := repetition.ProfileFamilyID(p)
	for i, host := range []string{"first.test", "second.test", "third.test"} {
		event := RepeatedOwnerEvent{Identity: "source-local-id", FamilyID: fid, Settings: settings, Profile: repeatedOwnerProfile(host, int64(i+1))}
		transition, err := PrepareRepeatedOwnerEvent(ctx, reader, event)
		if err != nil {
			t.Fatal(err)
		}
		applyOwnerRows(reader, transition.Mutations)
	}
	settings.StructureSimilarity = .96
	event := RepeatedOwnerEvent{Identity: "new-epoch", FamilyID: fid, Settings: settings, Profile: p}
	transition, err := PrepareRepeatedOwnerEvent(ctx, reader, event)
	if err != nil {
		t.Fatal(err)
	}
	if transition.State.Sites != 1 || transition.State.SupportSites != 1 || transition.State.Confirmed {
		t.Fatal("new epoch retained old membership credit", transition.State.Family)
	}
	applyOwnerRows(reader, transition.Mutations)
	// Changing only scheduling controls must not reapply an observation.
	event.Settings.Mode = "observe"
	event.Settings.AdmissionShare = 20
	if replay, err := PrepareRepeatedOwnerEvent(ctx, reader, event); err != nil || !replay.Replay {
		t.Fatal("scheduling-only change duplicated evidence", err)
	}
}

func TestRepeatedOwnerLargeEpochChangeHasBoundedResumableCollection(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	old := repetition.Default()
	old.FamilyWindow = 200
	p := repeatedOwnerProfile("original.test", 1)
	fid := repetition.ProfileFamilyID(p)
	epoch := repetition.SettingsEpoch(old)
	key := "repeated/family/" + fid
	state := repetition.FamilyState{Family: repetition.Family{ID: fid, Epoch: epoch, Sites: 200, SupportSites: 200, Confirmed: true}, Prototype: p}
	for i := 0; i < 200; i++ {
		profile := repeatedOwnerProfile(fmt.Sprintf("site-%d.test", i), int64(i+1))
		delivery := fmt.Sprintf("old-%d", i)
		ref := repeatedEventReference(epoch, profile.Site, delivery)
		state.Evidence = append(state.Evidence, repetition.Evidence{Site: profile.Site, Observation: repetition.Observation{URI: profile.URI, Event: ref, Family: fid, Timestamp: profile.Timestamp, Eligible: true}})
		reader[familyPrefix(key)+"observation/"+ref], _ = json.Marshal(repeatedOwnerObservation{Profile: profile, Delivery: delivery})
	}
	buffer := newBufferedEngine(evidenceCodecReader{reader})
	if _, err := (repeatedFramesStore{buffer}).applyOwner(ctx, key, state, "", "seed"); err != nil {
		t.Fatal(err)
	}
	var rows []Mutation
	for _, row := range buffer.writes {
		rows = append(rows, row)
	}
	applyOwnerRows(reader, rows)
	reader["native/repeated-event-mode/"+fid], _ = json.Marshal(repeatedOwnerMode{Version: 1, Structure: p.Structure})
	reader[string(familyDirectoryKey(key))], _ = json.Marshal(key)
	settings := repetition.Default()
	event := RepeatedOwnerEvent{Identity: "new-epoch", FamilyID: fid, Settings: settings, Profile: repeatedOwnerProfile("new.test", 300)}
	transition, err := PrepareRepeatedOwnerEvent(ctx, reader, event)
	if err != nil {
		t.Fatal(err)
	}
	if len(transition.Mutations) > 128 {
		t.Fatal("epoch reset rewrote unbounded old state")
	}
	applyOwnerRows(reader, transition.Mutations)
	if _, ok := reader["native/repeated-event-gc/"+fid]; !ok {
		t.Fatal("retirement work was not indexed")
	}
	passes := 0
	for {
		rows, n, done, err := PrepareRepeatedOwnerCollection(ctx, reader, fid)
		if err != nil || n > 125 || len(rows) > 127 {
			t.Fatal("collection exceeded bounded turn", n, len(rows), err)
		}
		applyOwnerRows(reader, rows)
		passes++
		if done {
			break
		}
		if passes > 10 {
			t.Fatal("retirement did not advance")
		}
		// Process-local state disappears; the durable job remains authoritative.
		reopened := codecScopeReader{}
		for key, value := range reader {
			reopened[key] = bytes.Clone(value)
		}
		reader = reopened
	}
	if passes < 2 {
		t.Fatal("large retirement was not split")
	}
	profiles, err := ReadRepeatedOwnerProfiles(ctx, reader, fid)
	if err != nil || len(profiles) != 1 || profiles[0].Site != "new.test" {
		t.Fatal("collection removed live evidence", err)
	}
	if rows, err := reader.Scan(ctx, []byte(familyPrefix(key)+"observation/"), nil, 128); err != nil || len(rows) != 1 {
		t.Fatal("old profile copies remain", len(rows), err)
	}
	if rows, _, done, err := PrepareRepeatedOwnerCollection(ctx, reader, fid); err != nil || !done || len(rows) != 0 {
		t.Fatal("completed collection was not idempotent", err)
	}
}

func TestRepeatedOwnerRejectsIneligibleOrCredentialBearingProfiles(t *testing.T) {
	settings := repetition.Default()
	for _, change := range []func(*repetition.Profile){func(p *repetition.Profile) { p.Destinations = nil }, func(p *repetition.Profile) { p.URI = "https://name:secret@site.test/page" }, func(p *repetition.Profile) { p.RequestedURI = "https://name:secret@source.test/" }} {
		p := repeatedOwnerProfile("site.test", 1)
		change(&p)
		transition, err := PrepareRepeatedOwnerEvent(context.Background(), codecScopeReader{}, RepeatedOwnerEvent{Identity: "invalid", FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p})
		if err == nil || len(transition.Mutations) != 0 {
			t.Fatal("ineligible or credential-bearing metadata was accepted", err)
		}
	}
}

func TestRepeatedOwnerReconciliationGenerationFencesAcknowledgments(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("source.test", 1)
	id := repetition.ProfileFamilyID(p)
	first := RepeatedOwnerEvent{Identity: "first", FamilyID: id, Settings: settings, Profile: p}
	transition, err := PrepareRepeatedOwnerEvent(ctx, reader, first)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, transition.Mutations)
	job, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
	if err != nil || job.Cursor != "" {
		t.Fatal(job, err)
	}
	observation, done, err := NextRepeatedOwnerObservation(ctx, reader, id, job.Cursor)
	if err != nil || done || observation.Delivery != "first" {
		t.Fatal(observation, done, err)
	}
	p.Timestamp = 2
	next := first
	next.Identity = "second"
	next.Profile = p
	transition, err = PrepareRepeatedOwnerEvent(ctx, reader, next)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, transition.Mutations)
	rows, ack, err := PrepareRepeatedOwnerReconcileAck(ctx, reader, id, job, observation.Reference, false)
	if err != nil || !ack {
		t.Fatal("concurrent arrival rewound active pass", ack, err)
	}
	applyOwnerRows(reader, rows)
	current, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
	if err != nil || current.Generation != job.Generation || current.Cursor != observation.Reference || current.Pending == "" {
		t.Fatal(current, err)
	}
	rows, ack, err = PrepareRepeatedOwnerReconcileAck(ctx, reader, id, current, "", true)
	if err != nil || !ack {
		t.Fatal(ack, err)
	}
	applyOwnerRows(reader, rows)
	followup, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id)
	if err != nil || followup.Generation != current.Pending || followup.Cursor != "" || followup.Pending != "" {
		t.Fatal("arrival behind cursor lost follow-up pass", followup, err)
	}
	rows, ack, err = PrepareRepeatedOwnerReconcileAck(ctx, reader, id, current, observation.Reference, false)
	if err != nil || ack || len(rows) != 0 {
		t.Fatal("prior generation advanced follow-up pass", ack, err)
	}
	rows, ack, err = PrepareRepeatedOwnerReconcileAck(ctx, reader, id, followup, "", true)
	if err != nil || !ack {
		t.Fatal(ack, err)
	}
	applyOwnerRows(reader, rows)
	if _, err := ReadRepeatedOwnerReconcileJob(ctx, reader, id); !errors.Is(err, ErrNotFound) {
		t.Fatal("completed job remained", err)
	}
	rows, ack, err = PrepareRepeatedOwnerReconcileAck(ctx, reader, id, current, observation.Reference, false)
	if err != nil || ack || len(rows) != 0 {
		t.Fatal("late acknowledgment revived removed job", ack, err)
	}
}
