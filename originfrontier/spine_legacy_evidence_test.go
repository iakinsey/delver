package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestLegacyDetectorMigrationPreservesWindowsAcrossShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, _ := ownerEventQueue(t, shards)
			settings := repetition.Default()
			q.options.RepeatedPages = &settings
			p := ownerEventProfile("host-0.test", 0, 1)
			family := repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(p), Epoch: repetition.SettingsEpoch(settings), Sites: 140, SupportSites: 3, Observations: 140, Confirmed: true, Exempt: true}, Prototype: p}
			for n := 0; n < 140; n++ {
				name := fmt.Sprintf("host-%d.test", n)
				family.Evidence = append(family.Evidence, repetition.Evidence{Site: name, Observation: repetition.Observation{URI: "https://" + name + "/page", Event: fmt.Sprintf("delivery-%d", n), Timestamp: int64(n + 1), Family: family.ID, Eligible: true}})
			}
			raw, _ := json.Marshal(family)
			row := frontier.ReplayDetectorRecord{Key: "repeated/family/" + family.ID, Value: raw}
			for replay := 0; replay < 2; replay++ {
				if e := q.ImportLegacyDetectorRecord(ctx, "migration", row); e != nil {
					t.Fatal(e)
				}
			}
			owner := int(layout.Owners[RepeatedFamilyBucket(family.ID)])
			view, e := stores[owner].acquireSpineView(true)
			if e != nil {
				t.Fatal(e)
			}
			reader := spineEvidenceReader{store: stores[owner], view: view}
			directory, e := reader.Scan(ctx, []byte("native/family-directory/"), nil, 1)
			if e != nil || len(directory) != 1 {
				t.Fatal(directory, e)
			}
			restored, e := codec.LegacyFamilyRecord(ctx, reader, directory[0])
			view.reader.release()
			if e != nil {
				t.Fatal(e)
			}
			var actual repetition.FamilyState
			if e = json.Unmarshal(restored.Value, &actual); e != nil || !reflect.DeepEqual(actual, family) {
				t.Fatal("family changed", e)
			}
			changed := row
			changed.Value = append([]byte(nil), row.Value...)
			family.Exempt = false
			changed.Value, _ = json.Marshal(family)
			if e = q.ImportLegacyDetectorRecord(ctx, "migration", changed); e == nil {
				t.Fatal("changed replay accepted")
			}
			member := frontier.ReplayDetectorRecord{Key: "repeated/member/" + family.ID + "/old-member.test", Value: json.RawMessage("9007199254740993")}
			if e = q.ImportLegacyDetectorRecord(ctx, "migration", member); e != nil {
				t.Fatal(e)
			}
			state := repetition.SiteState{Host: repetition.Host{Site: p.Site, Epoch: family.Epoch, Samples: 1, Eligible: 1, Family: family.ID, Dominance: 1}, Window: []repetition.Observation{family.Evidence[0].Observation}}
			raw, _ = json.Marshal(state)
			if e = q.ImportLegacyDetectorRecord(ctx, "migration", frontier.ReplayDetectorRecord{Key: "repeated/site/" + state.Site, Value: raw}); e != nil {
				t.Fatal(e)
			}
			siteOwner := layout.Owner(state.Site)
			view, e = stores[siteOwner].acquireSpineView(true)
			if e != nil {
				t.Fatal(e)
			}
			imported, e := (spineEvidenceReader{store: stores[siteOwner], view: view}).Get(ctx, []byte("repeated/site/"+state.Site))
			view.reader.release()
			if e != nil {
				t.Fatal(e)
			}
			siteRestored, e := codec.LegacyRepeatedSiteRecord(codec.Record{Key: []byte("repeated/site/" + state.Site), Value: imported})
			if e != nil {
				t.Fatal(e)
			}
			var actualSite repetition.SiteState
			if e = json.Unmarshal(siteRestored.Value, &actualSite); e != nil || !reflect.DeepEqual(actualSite, state) {
				t.Fatal("site changed", e)
			}
			// The live family owner can continue after conversion without trying to
			// interpret a legacy window entry as a missing native event.
			if _, _, e = q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "new", FamilyID: family.ID, Profile: ownerEventProfile("new.test", 0, 1000), Settings: settings}); e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestLegacyDetectorMigrationCommitFailureReplaysWithoutPartialActivation(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 2)
	p := ownerEventProfile("one.test", 0, 1)
	family := repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(p), Epoch: "epoch", Sites: 140}, Prototype: p}
	for n := 0; n < 140; n++ {
		name := fmt.Sprintf("host-%d.test", n)
		family.Evidence = append(family.Evidence, repetition.Evidence{Site: name, Observation: repetition.Observation{URI: "https://" + name + "/", Event: fmt.Sprint(n)}})
	}
	raw, _ := json.Marshal(family)
	row := frontier.ReplayDetectorRecord{Key: "repeated/family/" + family.ID, Value: raw}
	s := stores[int(layout.Owners[RepeatedFamilyBucket(family.ID)])]
	calls := 0
	fault := errors.New("injected activation failure")
	s.commitBatch = func(b *pebble.Batch) error {
		calls++
		if calls == 3 {
			return fault
		}
		return b.Commit(pebble.Sync)
	}
	if e := q.ImportLegacyDetectorRecord(ctx, "migration", row); !errors.Is(e, fault) {
		t.Fatal("missing injected failure", calls, e)
	}
	view, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	rows, e := (spineEvidenceReader{store: s, view: view}).Scan(ctx, []byte("native/family-directory/"), nil, 1)
	view.reader.release()
	if e != nil || len(rows) != 0 {
		t.Fatal("partial family activated", rows, e)
	}
	// A failed synchronous commit fences the owner. Resume through the
	// ordinary reopen path; retrying against a failed owner must not hide it.
	_ = s.Close()
	shard := layout.Shards[int(layout.Owners[RepeatedFamilyBucket(family.ID)])]
	s, e = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(int(layout.Owners[RepeatedFamilyBucket(family.ID)])), layout.CacheMiB/2, q.options.Policy)
	if e != nil {
		t.Fatal(e)
	}
	stores[int(layout.Owners[RepeatedFamilyBucket(family.ID)])] = s
	q.backends[int(layout.Owners[RepeatedFamilyBucket(family.ID)])] = &SpinePageBackend{Store: s}
	if e = q.ImportLegacyDetectorRecord(ctx, "migration", row); e != nil {
		t.Fatal(e)
	}
	// The fence is explicit: old readers reject the new imported window format.
	view, e = s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	format, e := s.preparedURLValue(view, []byte("format"))
	view.reader.release()
	if e != nil || string(format) != "resident-spine-29" {
		t.Fatal(string(format), e)
	}
}

func TestLegacyDetectorImportRejectsBlockedSupportingSite(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 4)
	p := ownerEventProfile("safe.test", 0, 1)
	family := repetition.FamilyState{Family: repetition.Family{ID: repetition.ProfileFamilyID(p), Epoch: "epoch", Representative: p.URI, Sites: 3}, Prototype: p, Evidence: []repetition.Evidence{{Site: "blocked.test", Observation: repetition.Observation{URI: "https://blocked.test/page", Event: "old", Timestamp: 1}}}}
	_, e := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(family)
	if e = q.ImportLegacyDetectorRecord(ctx, "migration", frontier.ReplayDetectorRecord{Key: "repeated/family/" + family.ID, Value: raw}); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal("supporting blocked site escaped fence", e)
	}
	s := stores[int(layout.Owners[RepeatedFamilyBucket(family.ID)])]
	view, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer view.reader.release()
	rows, e := (spineEvidenceReader{store: s, view: view}).Scan(ctx, nil, nil, 128)
	if e != nil || len(rows) != 0 {
		t.Fatal("blocked migration wrote metadata", len(rows), e)
	}
}
