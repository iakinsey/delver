package originfrontier

import (
	"context"
	"fmt"
	"sort"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

// A live delivery commits its initial source provenance after family evidence.
// Reconciliation operates on those receipts; it does not create them.
func commitRepeatedFixtureSource(t *testing.T, q *PagedQueue, e codec.RepeatedOwnerEvent) {
	t.Helper()
	if _, _, err := q.ApplyRepeatedSourceEvent(context.Background(), codec.RepeatedSourceEvent{Identity: e.Identity, FamilyID: e.FamilyID, Profile: e.Profile, Settings: e.Settings}); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatedOwnerConcurrentProposalsConvergeWithoutAliasing(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			q, stores, _, _ := ownerEventQueue(t, n)
			settings := repetition.Default()
			var proposed []codec.RepeatedOwnerEvent
			for i := 0; i < 3; i++ {
				p := ownerEventProfile(fmt.Sprintf("proposal-%d.test", i), 0, int64(i+1))
				if i > 0 {
					p.Structure[i-1] = uint64(900000 + i)
				}
				found, err := q.MatchRepeatedOwner(ctx, p, settings)
				if err != nil || found.FamilyID != "" {
					t.Fatal("empty proposal lookup changed", found, err)
				}
				proposed = append(proposed, codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p})
			}
			failures := make(chan error, 3)
			for _, e := range proposed {
				go func(e codec.RepeatedOwnerEvent) { _, _, err := q.ApplyRepeatedOwnerEvent(ctx, e); failures <- err }(e)
			}
			for range proposed {
				if err := <-failures; err != nil {
					t.Fatal(err)
				}
			}
			for _, e := range proposed {
				commitRepeatedFixtureSource(t, q, e)
			}
			ids := []string{proposed[0].FamilyID, proposed[1].FamilyID, proposed[2].FamilyID}
			sort.Strings(ids)
			target := ids[0]
			independent := ownerEventProfile("independent.test", 0, 10)
			independent.Text = trap.HashVector{101, 102, 103, 104, 105, 106, 107}
			independentID := repetition.ProfileFamilyID(independent)
			if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "independent", FamilyID: independentID, Settings: settings, Profile: independent}); err != nil {
				t.Fatal(err)
			}
			commitRepeatedFixtureSource(t, q, codec.RepeatedOwnerEvent{Identity: "independent", FamilyID: independentID, Settings: settings, Profile: independent})
			for _, event := range proposed {
				step, err := q.ReconcileRepeatedOwnerStep(ctx, event.FamilyID, "", settings)
				if err != nil || step.Done || step.Limited || step.Cursor == "" || step.FamilyID != target {
					t.Fatal("proposal did not converge", step, err)
				}
				before := int64(0)
				for _, s := range stores {
					before += s.syncCommits.Load()
				}
				again, err := q.ReconcileRepeatedOwnerStep(ctx, event.FamilyID, "", settings)
				after := int64(0)
				for _, s := range stores {
					after += s.syncCommits.Load()
				}
				if err != nil || again.Cursor != step.Cursor || before != after {
					t.Fatal("reconciliation replay duplicated delivery", again, err, before, after)
				}
			}
			var targetEvent codec.RepeatedOwnerEvent
			for _, event := range proposed {
				if event.FamilyID == target {
					targetEvent = event
				}
			}
			state, replay, err := q.ApplyRepeatedOwnerEvent(ctx, targetEvent)
			if err != nil || !replay || !state.Confirmed || state.SupportSites != 3 {
				t.Fatal("concurrent proposals remained unconfirmed", state.Family, err)
			}
			found, err := q.MatchRepeatedOwner(ctx, independent, settings)
			if err != nil || found.FamilyID != independentID {
				t.Fatal("independent content was merged", found, err)
			}
			step, err := q.ReconcileRepeatedOwnerStep(ctx, independentID, "", settings)
			if err != nil || step.FamilyID != independentID {
				t.Fatal("independent observation moved", step, err)
			}
			done, err := q.ReconcileRepeatedOwnerStep(ctx, independentID, step.Cursor, settings)
			if err != nil || !done.Done {
				t.Fatal("bounded pass did not finish", done, err)
			}
			changed := settings
			changed.TextSimilarity = 0.99
			if _, err := q.ReconcileRepeatedOwnerStep(ctx, independentID, "", changed); err == nil {
				t.Fatal("old evidence silently reused under changed settings")
			}
		})
	}
}

func TestRepeatedOwnerPendingReconciliationSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 4)
	settings := repetition.Default()
	var events []codec.RepeatedOwnerEvent
	for i := 0; i < 3; i++ {
		p := ownerEventProfile(fmt.Sprintf("restart-%d.test", i), 0, int64(i+1))
		if i > 0 {
			p.Structure[i-1] = uint64(900000 + i)
		}
		e := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p}
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		commitRepeatedFixtureSource(t, q, e)
		events = append(events, e)
	}
	// Destination effect commits, but the source operation loses its acknowledgment.
	if _, err := q.ReconcileRepeatedOwnerStep(ctx, events[0].FamilyID, "", settings); err != nil {
		t.Fatal(err)
	}
	for i, s := range stores {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		shard := layout.Shards[i]
		var err error
		stores[i], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(i), layout.CacheMiB/4, q.options.Policy)
		if err != nil {
			t.Fatal(err)
		}
		q.backends[i] = &SpinePageBackend{Store: stores[i]}
	}
	for _, e := range events {
		done := false
		for turn := 0; turn < 10; turn++ {
			step, ack, err := q.ReconcileRepeatedOwnerPending(ctx, e.FamilyID, settings)
			if err != nil || !ack {
				t.Fatal("durable reconciliation failed", step, ack, err)
			}
			if step.Done {
				done = true
				break
			}
		}
		if !done {
			t.Fatal("reconciliation did not drain")
		}
		if step, ack, err := q.ReconcileRepeatedOwnerPending(ctx, e.FamilyID, settings); err != nil || ack || !step.Done {
			t.Fatal("completed job repeated", step, ack, err)
		}
	}
	ids := []string{events[0].FamilyID, events[1].FamilyID, events[2].FamilyID}
	sort.Strings(ids)
	for _, e := range events {
		if e.FamilyID == ids[0] {
			state, _, err := q.ApplyRepeatedOwnerEvent(ctx, e)
			if err != nil || !state.Confirmed || state.SupportSites != 3 || state.Observations != 3 {
				t.Fatal("restart lost or duplicated observations", state.Family, err)
			}
		}
	}
}
