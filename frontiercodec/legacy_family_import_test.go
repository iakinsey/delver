package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

func TestLegacyFamilyImportKeepsDecisionsWithoutInventingProfiles(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	prototype := repeatedOwnerProfile("site-0.test", 1)
	prototype.Event = "original-0"
	family := repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(prototype), Epoch: repetition.SettingsEpoch(settings), Representative: prototype.URI, Sites: 3, SupportSites: 3, Confirmed: true, Exempt: true, Observations: 3}, Prototype: prototype}
	for n := 0; n < 3; n++ {
		p := repeatedOwnerProfile(fmt.Sprintf("site-%d.test", n), int64(n+1))
		p.Event = fmt.Sprintf("original-%d", n)
		family.Evidence = append(family.Evidence, repetition.Evidence{Site: p.Site, Observation: repetition.Observation{URI: p.URI, Event: p.Event, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt, Family: family.ID, Eligible: true}})
	}
	raw, e := json.Marshal(family)
	if e != nil {
		t.Fatal(e)
	}
	changes, e := PrepareLegacyRepeatedFamily(ctx, reader, "import", frontier.ReplayDetectorRecord{Key: "repeated/family/" + family.ID, Value: raw})
	if e != nil {
		t.Fatal(e)
	}
	applyOwnerRows(reader, changes)
	imported, e := ReadRepeatedOwnerState(ctx, reader, family.ID)
	if e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(imported.Family, family.Family) || len(imported.Evidence) != 3 {
		t.Fatal("import changed decisions", imported)
	}
	importedKnown, importedUnknown := 0, 0
	for _, ev := range imported.Evidence {
		observation, e := readRepeatedOwnerObservation(ctx, reader, family.ID, imported, ev)
		if e != nil || !observation.Imported || !validRepeatedObservationCursor(observation.Reference) {
			t.Fatal(observation, e)
		}
		if observation.Unavailable {
			importedUnknown++
			if len(observation.Profile.Text) > 0 || len(observation.Profile.Structure) > 0 || len(observation.Profile.Destinations) > 0 {
				t.Fatal("import manufactured a member profile")
			}
		} else {
			importedKnown++
			if !reflect.DeepEqual(observation.Profile, prototype) {
				t.Fatal("import changed known prototype")
			}
		}
	}
	if importedKnown != 1 || importedUnknown != 2 {
		t.Fatal("incorrect import coverage", importedKnown, importedUnknown)
	}
	if total, unavailable, e := LegacyRepeatedCoverage(ctx, imported); e != nil || total != 3 || unavailable != 2 {
		t.Fatal("coverage misreported", total, unavailable, e)
	}
	if _, e = ReadRepeatedOwnerProfiles(ctx, reader, family.ID); e == nil {
		t.Fatal("unavailable profiles reported as complete")
	}
	directoryKey := familyDirectoryKey("repeated/family/" + family.ID)
	restored, e := LegacyFamilyRecord(ctx, reader, Record{Key: directoryKey, Value: reader[string(directoryKey)]})
	if e != nil {
		t.Fatal(e)
	}
	var roundtrip repetition.FamilyState
	if e = json.Unmarshal(restored.Value, &roundtrip); e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(roundtrip, family) {
		t.Fatal("legacy round trip changed evidence, measurements or overrides", roundtrip, family)
	}
	// A compatible stored profile replaces its imported observation rather than
	// adding a second observation or an extra independent supporting site.
	next, e := PrepareRepeatedOwnerEvent(ctx, reader, RepeatedOwnerEvent{Identity: "stored-delivery", FamilyID: family.ID, Settings: settings, Profile: prototype})
	if e != nil {
		t.Fatal(e)
	}
	applyOwnerRows(reader, next.Mutations)
	hydrated, e := ReadRepeatedOwnerState(ctx, reader, family.ID)
	if e != nil {
		t.Fatal(e)
	}
	if len(hydrated.Evidence) != 3 || hydrated.Sites != 3 || !hydrated.Exempt {
		t.Fatal("hydration duplicated work or lost override", hydrated)
	}
	available := 0
	for _, ev := range hydrated.Evidence {
		o, e := readRepeatedOwnerObservation(ctx, reader, family.ID, hydrated, ev)
		if e != nil {
			t.Fatal(e)
		}
		if !o.Unavailable {
			available++
		}
	}
	if available != 1 {
		t.Fatal("wrong hydration coverage", available)
	}
}

func TestLegacyTrapCheckpointPreservesWindowAndContinuesReducer(t *testing.T) {
	ctx := context.Background()
	settings := trap.Default()
	first := ownerTrapObservation("alpha.test", 0, false)
	expected := trap.Family{ID: trap.FamilyID(first.Signature), Signature: first.Signature}
	for n := 0; n < 8; n++ {
		for _, host := range []string{"alpha.test", "beta.test", "gamma.test"} {
			expected = trap.AdvanceFamily(expected, ownerTrapObservation(host, n, false), &settings).Family
		}
	}
	raw, e := json.Marshal(expected)
	if e != nil {
		t.Fatal(e)
	}
	key := "trap/family/" + expected.ID
	changes, e := PrepareLegacyTrapFamily(ctx, frontier.ReplayDetectorRecord{Key: key, Value: raw})
	if e != nil {
		t.Fatal(e)
	}
	reader := codecScopeReader{}
	applyOwnerRows(reader, changes)
	loaded, _, e := (FamilyParts{evidenceReaderEngine{reader}}).LoadTrap(ctx, key)
	if e != nil || !reflect.DeepEqual(loaded, expected) {
		t.Fatal("checkpoint changed detector history", e)
	}
	observation := ownerTrapObservation("alpha.test", 9, false)
	want := trap.AdvanceFamily(expected, observation, &settings)
	next, e := PrepareTrapOwnerEvent(ctx, reader, TrapOwnerEvent{Identity: "new", FamilyID: expected.ID, At: 100, Observation: observation, Settings: settings}, nil, "")
	if e != nil || !reflect.DeepEqual(next.Family, want.Family) || next.Result.Novelty != want.Novelty || next.Result.Redundancy != want.Redundancy || next.Result.FreshLinks != want.FreshLinks {
		t.Fatal("continued reducer changed", e)
	}
	applyOwnerRows(reader, next.Mutations)
	directoryKey := familyDirectoryKey(key)
	exported, e := LegacyFamilyRecord(ctx, reader, Record{Key: directoryKey, Value: reader[string(directoryKey)]})
	if e != nil {
		t.Fatal(e)
	}
	var actual trap.Family
	if e = json.Unmarshal(exported.Value, &actual); e != nil || !reflect.DeepEqual(actual, want.Family) {
		t.Fatal("reverse projection changed checkpoint", e)
	}
}

func TestLegacyRepeatedSiteIdentityRoundTrip(t *testing.T) {
	state := repetition.SiteState{Host: repetition.Host{Site: "alpha.test", Epoch: "preserved"}, Window: []repetition.Observation{{URI: "https://alpha.test/a", Event: "delivery-id", Timestamp: 10, QueuedAt: 9, Family: "family", Eligible: true}}}
	raw, _ := json.Marshal(state)
	imported, e := LegacyRepeatedSite(frontier.ReplayDetectorRecord{Key: "repeated/site/alpha.test", Value: raw})
	if e != nil {
		t.Fatal(e)
	}
	exported, e := LegacyRepeatedSiteRecord(imported)
	if e != nil {
		t.Fatal(e)
	}
	var actual repetition.SiteState
	if e = json.Unmarshal(exported.Value, &actual); e != nil || !reflect.DeepEqual(state, actual) {
		t.Fatal("source identities changed", e)
	}
}
