package originfrontier

import (
	"context"
	"fmt"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
)

func TestRepeatedPassSharesReadsWithoutSharingContentDecisions(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, _, _, policy := ownerEventQueue(t, shards)
			settings := repetition.Default()
			first := ownerEventProfile("first.test", 0, 1)
			second := ownerEventProfile("second.test", 0, 2)
			second.Text = trap.HashVector{10, 11, 12, 13, 14, 15, 16}
			second.Destinations = repetition.DestinationVector{20, 21, 22}
			for i, p := range []repetition.Profile{first, second} {
				_, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p})
				if err != nil {
					t.Fatal(err)
				}
			}
			mixed := first
			mixed.Destinations = second.Destinations
			memo := &repeatedReconcileMemo{fence: policy.WriteFence()}
			gotIDs := map[string]bool{}
			for i, p := range []repetition.Profile{first, second, mixed} {
				want, err := q.MatchRepeatedOwner(ctx, p, settings)
				if err != nil {
					t.Fatal(err)
				}
				got, err := q.repeatedReconcileMatch(ctx, p, settings, memo)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("query%d reused a different content decision: got%+v want%+v", i, got, want)
				}
				gotIDs[got.FamilyID] = true
			}
			if len(gotIDs) != 3 || !gotIDs[""] || q.repeatedLookupReuses.Load() != 2 {
				t.Fatal("fixture did not exercise two families and an independent-content rejection", gotIDs, q.repeatedLookupReuses.Load())
			}
			changed := ownerEventProfile("other-structure.test", 1000, 3)
			want, err := q.MatchRepeatedOwner(ctx, changed, settings)
			if err != nil {
				t.Fatal(err)
			}
			got, err := q.repeatedReconcileMatch(ctx, changed, settings, memo)
			if err != nil || got != want || got.FamilyID != "" {
				t.Fatal("different structural neighborhood reused", got, want, err)
			}
			policy.Trigger(first.URI, "synthetic", "crawl", "run", 0)
			if _, err := q.repeatedReconcileMatch(ctx, first, settings, memo); err == nil {
				t.Fatal("policy change did not fence pass-local candidates")
			}
		})
	}
}
