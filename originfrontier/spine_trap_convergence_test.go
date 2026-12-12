package originfrontier

import (
	"context"
	"fmt"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/trap"
)

func TestTrapProposalsConvergeWithinExistingObservationBound(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		for _, independent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%t", n, independent), func(t *testing.T) {
				ctx := context.Background()
				q, _, _, _ := ownerEventQueue(t, n)
				settings := trap.Default()
				var proposals []codec.TrapOwnerEvent
				observation := func(member, round int) trap.Observation {
					o := nativeTrapObservation(fmt.Sprintf("proposal-%d.test", member), 0, round)
					if member > 0 {
						o.Signature[member-1] = uint64(900000 + member)
					}
					if independent {
						o.Patterns = make(trap.HashVector, 8)
						for i := range o.Patterns {
							o.Patterns[i] = uint64(member*100000 + round*100 + i + 1000)
						}
					}
					return o
				}
				for member := 0; member < 3; member++ {
					o := observation(member, 0)
					match, err := q.MatchTrapOwner(ctx, o, settings)
					if err != nil || match.FamilyID != "" {
						t.Fatal(match, err)
					}
					proposals = append(proposals, codec.TrapOwnerEvent{Identity: "first", FamilyID: trap.FamilyID(o.Signature), At: 1, Observation: o, Settings: settings})
				}
				failures := make(chan error, 3)
				for _, event := range proposals {
					go func(e codec.TrapOwnerEvent) { _, err := q.ApplyTrapOwnerEvent(ctx, e); failures <- err }(event)
				}
				for range proposals {
					if err := <-failures; err != nil {
						t.Fatal(err)
					}
				}
				matches := map[string]bool{}
				target := ""
				for _, event := range proposals {
					match, err := q.MatchTrapOwner(ctx, event.Observation, settings)
					if err != nil {
						t.Fatal(err)
					}
					matches[match.FamilyID] = true
					target = match.FamilyID
				}
				if len(matches) != 1 {
					t.Fatal("concurrent proposals retained independent exact-prototype preference", matches)
				}
				detectedAt := 0
				for round := 1; round < 20; round++ {
					for member := 0; member < 3; member++ {
						o := observation(member, round)
						match, err := q.MatchTrapOwner(ctx, o, settings)
						if err != nil || match.Limited || match.FamilyID != target {
							t.Fatal("established family did not retain qualifying evidence", round, member, match, err)
						}
						result, err := q.ApplyTrapOwnerEvent(ctx, codec.TrapOwnerEvent{Identity: fmt.Sprint(round), FamilyID: match.FamilyID, At: int64(round*3 + member + 2), Observation: o, Settings: settings})
						if err != nil {
							t.Fatal(err)
						}
						if result.Current != nil {
							if independent {
								t.Fatal("changing discoveries triggered exclusion")
							}
							if detectedAt == 0 {
								detectedAt = round + 1
							}
						}
					}
				}
				if !independent && (detectedAt == 0 || detectedAt > 20) {
					t.Fatal("proposal loss exceeded existing per-site acceptance window", detectedAt)
				}
				t.Logf("shards=%d control=%t detected_at_site_observation=%d; no observation replay or new fetch", n, independent, detectedAt)
			})
		}
	}
}
