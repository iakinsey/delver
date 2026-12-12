package originfrontier

import (
	"context"
	"fmt"
	"sort"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedMaintenanceDrainsConcurrentProposalsAndSourceAssignments(t *testing.T) {
	ctx := context.Background()
	q, stores, _, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	q.options.RepeatedPages = &settings
	var events []codec.RepeatedOwnerEvent
	var ids []string
	for i := 0; i < 3; i++ {
		p := ownerEventProfile(fmt.Sprintf("source-%d.test", i), 0, int64(i+1))
		if i > 0 {
			p.Structure[i-1] = uint64(900000 + i)
		}
		e := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p}
		events = append(events, e)
		ids = append(ids, e.FamilyID)
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		commitRepeatedFixtureSource(t, q, e)
	}
	sort.Strings(ids)
	target := ids[0]
	remaining := func() bool {
		t.Helper()
		for _, s := range stores {
			view, err := s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := (spineEvidenceReader{store: s, view: view}).Scan(ctx, []byte("native/repeated-event-reconcile/"), nil, 1)
			view.reader.release()
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) > 0 {
				return true
			}
		}
		return false
	}
	for turn := 0; remaining() && turn < 100; turn++ {
		if _, err := q.ProcessRepeatedMaintenance(ctx); err != nil {
			t.Fatal("ordinary bounded maintenance failed", err)
		}
	}
	if remaining() {
		t.Fatal("reconciliation accrued unfinished debt")
	}
	for _, e := range events {
		state, replay, err := q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: e.Identity, FamilyID: target, Profile: e.Profile, Settings: settings})
		if err != nil || !replay || state.Family != target || state.Samples != 1 {
			t.Fatal("source classification did not follow convergence", state, replay, err)
		}
		if e.FamilyID == target {
			family, _, err := q.ApplyRepeatedOwnerEvent(ctx, e)
			if err != nil || !family.Confirmed || family.SupportSites != 3 {
				t.Fatal("target was not confirmed", family.Family, err)
			}
		}
	}
	if worked, err := q.ProcessRepeatedMaintenance(ctx); err != nil || worked {
		t.Fatal("empty maintenance did not settle", worked, err)
	}
}

func TestRepeatedMaintenanceErrorDoesNotPinUnrelatedReadyFamily(t *testing.T) {
	ctx := context.Background()
	q, _, _, policy := ownerEventQueue(t, 1)
	settings := repetition.Default()
	q.options.RepeatedPages = &settings
	events := []codec.RepeatedOwnerEvent{}
	for i := 0; i < 2; i++ {
		p := ownerEventProfile(fmt.Sprintf("family-%d.test", i), uint64(i*10000), int64(i+1))
		e := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: repetition.ProfileFamilyID(p), Profile: p, Settings: settings}
		events = append(events, e)
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		commitRepeatedFixtureSource(t, q, e)
	}
	sort.Slice(events, func(i, j int) bool { return events[i].FamilyID < events[j].FamilyID })
	if _, err := policy.Trigger(events[0].Profile.URI, "synthetic", "crawl", "run", 0); err != nil && err != protection.ErrBlocked {
		t.Fatal(err)
	}
	if _, err := q.ProcessRepeatedMaintenance(ctx); err == nil {
		t.Fatal("blocked family failure was hidden")
	}
	if worked, err := q.ProcessRepeatedMaintenance(ctx); err != nil || !worked {
		t.Fatal("blocked prefix pinned unrelated maintenance", worked, err)
	}
}
