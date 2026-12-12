package frontiercodec

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func ownerTrapObservation(host string, round int, independent bool) trap.Observation {
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	patterns := trap.HashVector{1, 2, 3, 4, 5, 6, 7, 8}
	if independent {
		patterns = make(trap.HashVector, 8)
		for i := range patterns {
			patterns[i] = uint64(round*100 + i + 1000)
		}
	}
	seed := uint64(0)
	for _, v := range host {
		seed = seed*131 + uint64(v)
	}
	targets := make(trap.HashVector, 8)
	for i := range targets {
		targets[i] = seed + uint64(round*100+i+1)
	}
	return trap.Observation{URI: fmt.Sprintf("https://%s/page/%d", host, round), Site: host, Signature: signature, Tokens: 20, Links: 8, Patterns: patterns, Targets: targets, Destinations: []string{"outside.test"}, CrossSiteLinks: 1}
}

func TestTrapOwnerEventsMatchExistingReducerAndReplay(t *testing.T) {
	for _, independent := range []bool{false, true} {
		t.Run(fmt.Sprint(independent), func(t *testing.T) {
			ctx := context.Background()
			reader := codecScopeReader{}
			settings := trap.Default()
			var expected trap.Family
			var cached *trap.Family
			digest := ""
			decisions := 0
			for round := 0; round < 20; round++ {
				for member, host := range []string{"alpha.test", "beta.test", "gamma.test"} {
					o := ownerTrapObservation(host, round, independent)
					event := TrapOwnerEvent{Identity: fmt.Sprintf("%d/%d", round, member), FamilyID: trap.FamilyID(o.Signature), At: int64(round*3 + member + 1), Observation: o, Settings: settings}
					if expected.ID == "" {
						expected = trap.Family{ID: event.FamilyID, Signature: append([]uint64(nil), o.Signature...)}
					}
					advance := trap.AdvanceFamily(expected, o, &settings)
					expected = advance.Family
					transition, err := PrepareTrapOwnerEvent(ctx, reader, event, cached, digest)
					if err != nil {
						t.Fatal(round, member, err)
					}
					if len(transition.Mutations) > 128 || transition.Result.Replay || !reflect.DeepEqual(transition.Family, expected) || transition.Result.Novelty != advance.Novelty || transition.Result.Redundancy != advance.Redundancy || transition.Result.FreshLinks != advance.FreshLinks {
						t.Fatal("owner changed detector calculation", round, member)
					}
					applyOwnerRows(reader, transition.Mutations)
					next := transition.Family
					cached = &next
					digest = transition.Digest
					for _, row := range transition.Mutations {
						if len(row.Key) >= len("native/trap-owner-effects/") && string(row.Key[:len("native/trap-owner-effects/")]) == "native/trap-owner-effects/" {
							decisions++
						}
					}
					replay, err := PrepareTrapOwnerEvent(ctx, reader, event, cached, digest)
					if err != nil || !replay.Result.Replay || len(replay.Mutations) != 0 {
						t.Fatal("trap replay was not idempotent", err)
					}
					changed := event
					changed.Observation.Tokens++
					if _, err := PrepareTrapOwnerEvent(ctx, reader, changed, cached, digest); err == nil {
						t.Fatal("changed trap delivery was accepted")
					}
				}
			}
			if independent && decisions != 0 {
				t.Fatal("shared structure excluded independent discoveries", decisions)
			}
			if !independent && decisions != 1 {
				t.Fatal("trap did not produce one bounded new-decision chunk", decisions)
			}
			// Restart/miss reconstructs the same evidence from the authoritative log.
			loaded, _, err := (FamilyParts{evidenceCodecReader{reader}}).LoadTrap(ctx, "trap/family/"+expected.ID)
			if err != nil || !reflect.DeepEqual(loaded, expected) {
				t.Fatal("event replay changed family state", err)
			}
		})
	}
}
