package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
)

func nativeTrapObservation(host string, seed uint64, round int) trap.Observation {
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = seed + uint64(i+1)
	}
	targetSeed := uint64(0)
	for _, v := range host {
		targetSeed = targetSeed*131 + uint64(v)
	}
	targets := make(trap.HashVector, 8)
	for i := range targets {
		targets[i] = targetSeed + uint64(round*100+i+1)
	}
	return trap.Observation{URI: fmt.Sprintf("https://%s/page/%d", host, round), Site: host, Signature: signature, Patterns: trap.HashVector{1, 2, 3, 4, 5, 6, 7, 8}, Targets: targets, Destinations: []string{"outside.test"}, Links: 8, CrossSiteLinks: 1, Tokens: 20}
}

func TestTrapOwnerUsesOneTwoFourEightPhysicalShards(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, _ := ownerEventQueue(t, n)
			settings := trap.Default()
			families := map[int]uint64{}
			for seed := uint64(0); len(families) < n && seed < 4096; seed++ {
				o := nativeTrapObservation("fixture.test", seed*100, 0)
				node := int(layout.Owners[TrapFamilyBucket(trap.FamilyID(o.Signature))])
				if _, ok := families[node]; !ok {
					families[node] = seed * 100
				}
			}
			if len(families) != n {
				t.Fatal("fixture missed a physical family owner")
			}
			for node := 0; node < n; node++ {
				seed := families[node]
				var last codec.TrapOwnerEvent
				var current codec.TrapOwnerResult
				for round := 0; round < 12; round++ {
					for member := 0; member < 3; member++ {
						o := nativeTrapObservation(fmt.Sprintf("owner-%d-site-%d.test", node, member), seed, round)
						last = codec.TrapOwnerEvent{Identity: fmt.Sprint(round), FamilyID: trap.FamilyID(o.Signature), At: int64(round*3 + member + 1), Observation: o, Settings: settings}
						before := make([]int64, n)
						for i, s := range stores {
							before[i] = s.syncCommits.Load()
						}
						var err error
						current, err = q.ApplyTrapOwnerEvent(ctx, last)
						if err != nil {
							t.Fatal("native trap event failed", node, err)
						}
						for i, s := range stores {
							want := before[i]
							if i == node {
								want++
							}
							if s.syncCommits.Load() != want {
								t.Fatal("trap event wrote to wrong owner", node, i)
							}
						}
					}
				}
				if current.Current == nil || current.Current.Sites != 3 {
					t.Fatal("cross-site family did not detect trap", current)
				}
				before := stores[node].syncCommits.Load()
				replay, err := q.ApplyTrapOwnerEvent(ctx, last)
				if err != nil || !replay.Replay || stores[node].syncCommits.Load() != before {
					t.Fatal("trap replay added a commit", err)
				}
				if n > 1 {
					if _, err := stores[(node+1)%n].ApplyTrapOwnerEvent(ctx, last); !errors.Is(err, ErrFenced) {
						t.Fatal("foreign family owner accepted event", err)
					}
				}
				// Exclusion belongs to the canonical-site owner, not the family shard.
				blocked, err := q.ApplyTrapSiteDecision(ctx, *current.Current)
				if err != nil || !blocked {
					t.Fatal("site owner rejected eligible decision", blocked, err)
				}
				if blocked, err := q.TrapSiteBlocked(ctx, last.Observation.URI); err != nil || !blocked {
					t.Fatal("site exclusion not durable", blocked, err)
				}
			}
			// Fractions are shared with the existing configured64MiB budget: onequarter
			// family state (trap heads plus repeated lookup), onequarter read cache,
			// onehalf maximum write buffers.
			totalBudget := int64(0)
			for _, s := range stores {
				totalBudget += s.trapResident.budget
				if directory := s.view.Load().repeatedLookup; directory != nil {
					totalBudget += directory.budget
					if directory.used > directory.budget {
						t.Fatal("resident repeated directory budget exceeded")
					}
				}
				if s.trapResident.bytes > s.trapResident.budget || len(s.trapResident.heads) > s.trapResident.limit {
					t.Fatal("resident family budget exceeded")
				}
			}
			if totalBudget != 16<<20 {
				t.Fatal("family budget multiplied by shard count", totalBudget)
			}
		})
	}
}

func TestNativeTrapPurgeClearsResidentAndDurableCopies(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 4)
	o := nativeTrapObservation("blocked.test", 0, 0)
	event := codec.TrapOwnerEvent{Identity: "delivery", FamilyID: trap.FamilyID(o.Signature), At: 1, Observation: o, Settings: trap.Default()}
	if _, err := q.ApplyTrapOwnerEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	node := int(layout.Owners[TrapFamilyBucket(event.FamilyID)])
	if len(stores[node].trapResident.heads) != 1 {
		t.Fatal("fixture did not populate resident evidence")
	}
	if _, err := policy.Trigger(o.URI, "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if err := q.cleanNativeMetadata(ctx, match, true); err != nil {
		t.Fatal("trap cleanup failed", err)
	}
	if err := q.cleanNativeMetadata(ctx, match, false); err != nil {
		t.Fatal("trap cleanup verification failed", err)
	}
	if len(stores[node].trapResident.heads) != 0 {
		t.Fatal("resident cache retained restricted locations")
	}
	if _, err := q.ApplyTrapOwnerEvent(ctx, event); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked trap event resurrected state", err)
	}
}

func TestTrapOwnerCommitFailureCannotPublishResidentState(t *testing.T) {
	for _, afterSync := range []bool{false, true} {
		t.Run(fmt.Sprint(afterSync), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, policy := ownerEventQueue(t, 4)
			o := nativeTrapObservation("site.test", 0, 0)
			event := codec.TrapOwnerEvent{Identity: "delivery", FamilyID: trap.FamilyID(o.Signature), At: 1, Observation: o, Settings: trap.Default()}
			node := int(layout.Owners[TrapFamilyBucket(event.FamilyID)])
			s := stores[node]
			fault := errors.New("controlled trap commit boundary")
			s.commitBatch = func(batch *pebble.Batch) error {
				if afterSync {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return fault
			}
			if _, err := q.ApplyTrapOwnerEvent(ctx, event); !errors.Is(err, fault) {
				t.Fatal("trap fault was not exercised", err)
			}
			if len(s.trapResident.heads) != 0 {
				t.Fatal("unacknowledged state entered resident family map")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			shard := layout.Shards[node]
			var err error
			stores[node], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/4, policy)
			if err != nil {
				t.Fatal(err)
			}
			q.backends[node] = &SpinePageBackend{Store: stores[node]}
			result, err := q.ApplyTrapOwnerEvent(ctx, event)
			if err != nil || result.Replay != afterSync {
				t.Fatal("trap recovery lost or duplicated event", result, err)
			}
		})
	}
}
