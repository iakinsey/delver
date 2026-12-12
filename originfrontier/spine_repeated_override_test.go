package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedOwnerExemptionSyncReplayAndRecovery(t *testing.T) {
	for _, fault := range []string{"none", "before-sync", "after-sync"} {
		t.Run(fault, func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, policy := ownerEventQueue(t, 2)
			var id string
			for i := 0; i < 3; i++ {
				p := ownerEventProfile(fmt.Sprintf("member-%d.test", i), 0, int64(i+1))
				id = repetition.ProfileFamilyID(p)
				if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: id, Settings: repetition.Default(), Profile: p}); err != nil {
					t.Fatal(err)
				}
			}
			node := int(layout.Owners[RepeatedFamilyBucket(id)])
			s := stores[node]
			failure := errors.New("controlled override commit fault")
			if fault != "none" {
				s.commitBatch = func(b *pebble.Batch) error {
					if fault == "after-sync" {
						if err := b.Commit(pebble.Sync); err != nil {
							return err
						}
					}
					return failure
				}
				if _, _, err := s.SetRepeatedOwnerExemption(ctx, id, true); !errors.Is(err, failure) {
					t.Fatal("commit failure hidden", err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			shard := layout.Shards[node]
			var err error
			stores[node], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/2, policy)
			if err != nil {
				t.Fatal(err)
			}
			s = stores[node]
			q.backends[node] = &SpinePageBackend{Store: s}
			for i, exempt := range []bool{true, false, true} {
				state, replay, err := s.SetRepeatedOwnerExemption(ctx, id, exempt)
				if err != nil || state.Exempt != exempt || !state.Confirmed || state.Observations != 3 || replay != (i == 0 && fault == "after-sync") {
					t.Fatal("override lost state or replay identity", state.Family, replay, err)
				}
				before := s.syncCommits.Load()
				if _, replay, err := s.SetRepeatedOwnerExemption(ctx, id, exempt); err != nil || !replay || s.syncCommits.Load() != before {
					t.Fatal("idempotent override wrote or failed", replay, err)
				}
			}
			rows, err := s.ReportEffects(ctx, 0, 128)
			if err != nil || len(rows) != 6 {
				t.Fatal("override and report did not commit together", len(rows), err)
			}
			seen := map[string]bool{}
			for i, row := range rows {
				if seen[row.Identity] || len(row.Repeated) != 1 {
					t.Fatal("duplicate report identity", row.Identity)
				}
				seen[row.Identity] = true
				if i >= 3 && row.Repeated[0].Families[0].Exempt != (i != 4) {
					t.Fatal("wrong durable exemption projection")
				}
			}
			other := stores[(node+1)%2]
			if _, _, err := other.SetRepeatedOwnerExemption(ctx, id, false); !errors.Is(err, ErrFenced) {
				t.Fatal("foreign owner accepted exemption", err)
			}
			if _, err := policy.Trigger("https://member-0.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
				t.Fatal(err)
			}
			before := s.syncCommits.Load()
			if _, _, err := s.SetRepeatedOwnerExemption(ctx, id, false); !errors.Is(err, protection.ErrBlocked) || s.syncCommits.Load() != before {
				t.Fatal("override bypassed protection fence", err)
			}
		})
	}
}

func TestRepeatedOwnerExemptionLateQuarantineRejectsCommit(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 2)
	p := ownerEventProfile("late.test", 0, 1)
	id := repetition.ProfileFamilyID(p)
	if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "initial", FamilyID: id, Settings: repetition.Default(), Profile: p}); err != nil {
		t.Fatal(err)
	}
	s := stores[int(layout.Owners[RepeatedFamilyBucket(id)])]
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	blocker := make(chan error, 1)
	go func() {
		blocker <- s.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return errSpineAlreadyCommitted }}).err
	}()
	<-entered
	result := make(chan error, 1)
	go func() { _, _, err := s.SetRepeatedOwnerExemption(ctx, id, true); result <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for len(s.writes) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(s.writes) == 0 {
		t.Fatal("override did not reach owner mailbox")
	}
	if _, err := policy.Trigger(p.URI, "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	before := s.syncCommits.Load()
	close(release)
	if err := <-blocker; err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, protection.ErrBlocked) && !errors.Is(err, protection.ErrChanged) {
		t.Fatal("late quarantine did not reject override", err)
	}
	if s.syncCommits.Load() != before || s.failure.Load() != nil {
		t.Fatal("rejected override committed or poisoned owner")
	}
	rows, err := s.ReportEffects(ctx, 0, 128)
	if err != nil || len(rows) != 1 || rows[0].Repeated[0].Families[0].Exempt {
		t.Fatal("rejected override changed durable projection", err)
	}
}

func TestRepeatedOwnerExemptionRoutesAcrossPhysicalShards(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, _ := ownerEventQueue(t, n)
			covered := map[int]bool{}
			for seed := uint64(0); len(covered) < n && seed < 4096; seed++ {
				p := ownerEventProfile("fixture.test", seed*100, 1)
				id := repetition.ProfileFamilyID(p)
				node := int(layout.Owners[RepeatedFamilyBucket(id)])
				if covered[node] {
					continue
				}
				covered[node] = true
				if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "delivery", FamilyID: id, Settings: repetition.Default(), Profile: p}); err != nil {
					t.Fatal(err)
				}
				before := make([]int64, n)
				for i, s := range stores {
					before[i] = s.syncCommits.Load()
				}
				if state, replay, err := q.SetRepeatedOwnerExemption(ctx, id, true); err != nil || replay || !state.Exempt {
					t.Fatal(state.Family, replay, err)
				}
				for i, s := range stores {
					want := before[i]
					if i == node {
						want++
					}
					if s.syncCommits.Load() != want {
						t.Fatal("override wrote beyond its assigned owner", node, i)
					}
				}
			}
			if len(covered) != n {
				t.Fatal("fixture did not exercise every physical shard")
			}
		})
	}
}
