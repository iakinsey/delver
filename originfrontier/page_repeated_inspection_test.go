package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestNativeRepeatedInspectionAcrossPhysicalShardsAndProtection(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, _, _, policy := ownerEventQueue(t, shards)
			settings := repetition.Default()
			q.options.RepeatedPages = &settings
			var family string
			for member := 0; member < 3; member++ {
				p := ownerEventProfile(fmt.Sprintf("member-%d.test", member), 0, int64(member+1))
				family = repetition.ProfileFamilyID(p)
				e := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(member), FamilyID: family, Profile: p, Settings: settings}
				if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, e); err != nil {
					t.Fatal(err)
				}
				commitRepeatedFixtureSource(t, q, e)
			}
			page, err := q.RepeatedPages(ctx, "", "", 50)
			if err != nil || len(page.Families) != 1 || page.Families[0].ID != family || !page.Families[0].Confirmed {
				t.Fatal(page, err)
			}
			// The query finds a non-prototype member through its retained site window.
			page, err = q.RepeatedPages(ctx, "member-2", "", 50)
			if err != nil || len(page.Families) != 1 || page.Families[0].ID != family {
				t.Fatal("member query", page, err)
			}
			first, err := q.RepeatedMembers(ctx, family, "", "", 1)
			if err != nil || len(first.Hosts) != 1 || first.After == "" || first.Hosts[0].FamilyObservations != 1 {
				t.Fatal(first, err)
			}
			second, err := q.RepeatedMembers(ctx, family, "", first.After, 100)
			if err != nil || len(second.Hosts) != 2 || second.Hosts[0].Site == first.Hosts[0].Site {
				t.Fatal(second, err)
			}
			if _, err = policy.Trigger("https://member-2.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
				t.Fatal(err)
			}
			members, err := q.RepeatedMembers(ctx, family, "", "", 100)
			if err != nil || len(members.Hosts) != 2 {
				t.Fatal("blocked member remained", members, err)
			}
			page, err = q.RepeatedPages(ctx, "member-2", "", 50)
			if err != nil || len(page.Families) != 0 {
				t.Fatal("blocked site query remained", page, err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err = q.RepeatedPages(cancelled, "", "", 50); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		})
	}
}
