package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

func ownerEventProfile(host string, seed uint64, at int64) repetition.Profile {
	uri := "https://" + host + "/page"
	sig := make(trap.HashVector, 64)
	for i := range sig {
		sig[i] = seed + uint64(i) + 1
	}
	return repetition.Profile{URI: uri, Site: site.Key(uri), Event: "same-request-id", Timestamp: at, Structure: sig, Text: trap.HashVector{1, 2, 3, 4, 5, 6, ^uint64(0)}, Destinations: repetition.DestinationVector{1, 2, 3}}
}

func ownerEventQueue(t *testing.T, n int) (*PagedQueue, []*SpineStore, *Layout, *protection.Policy) {
	t.Helper()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	layout, err := NewLayout(root, n)
	if err != nil {
		t.Fatal(err)
	}
	stores := make([]*SpineStore, n)
	backends := make([]pageBackend, n)
	for i, shard := range layout.Shards {
		stores[i], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(i), layout.CacheMiB/n, policy)
		if err != nil {
			t.Fatal(err)
		}
		backends[i] = &SpinePageBackend{Store: stores[i]}
	}
	t.Cleanup(func() {
		for _, s := range stores {
			if s != nil {
				s.Close()
			}
		}
	})
	if err := WriteLayout(filepath.Join(root, "ownership.json"), layout); err != nil {
		t.Fatal(err)
	}
	return &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Layout: &layout, Policy: policy}}, backends: backends}, stores, &layout, policy
}

func TestRepeatedOwnerRoutesOnOneTwoFourEightShardsAndRecovers(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, _ := ownerEventQueue(t, n)
			settings := repetition.Default()
			families := map[int]repetition.Profile{}
			for seed := uint64(0); len(families) < n && seed < 4096; seed++ {
				p := ownerEventProfile("initial.test", seed*100, 1)
				id := repetition.ProfileFamilyID(p)
				node := int(layout.Owners[RepeatedFamilyBucket(id)])
				if _, ok := families[node]; !ok {
					families[node] = p
				}
			}
			if len(families) != n {
				t.Fatal("fixture did not cover all physical owners")
			}
			var events []codec.RepeatedOwnerEvent
			for node := 0; node < n; node++ {
				proto := families[node]
				id := repetition.ProfileFamilyID(proto)
				for member := 0; member < 3; member++ {
					p := ownerEventProfile(fmt.Sprintf("node-%d-site-%d.test", node, member), proto.Structure[0]-1, int64(member+1))
					event := codec.RepeatedOwnerEvent{Identity: "source-local-delivery", FamilyID: id, Settings: settings, Profile: p}
					before := make([]int64, n)
					for i, s := range stores {
						before[i] = s.syncCommits.Load()
					}
					state, replay, err := q.ApplyRepeatedOwnerEvent(ctx, event)
					if err != nil || replay {
						t.Fatal("routed event failed", node, err)
					}
					for i, s := range stores {
						want := before[i]
						if i == node {
							want++
						}
						if s.syncCommits.Load() != want {
							t.Fatal("event wrote to another owner or added commits", node, i)
						}
					}
					if member == 2 && (!state.Confirmed || state.SupportSites != 3 || state.Sites != 3) {
						t.Fatal("family did not confirm across independent sites", node, state.Family)
					}
					events = append(events, event)
					if n > 1 {
						wrong := stores[(node+1)%n]
						if _, _, err := wrong.ApplyRepeatedOwnerEvent(ctx, event); !errors.Is(err, ErrFenced) {
							t.Fatal("foreign owner accepted family", err)
						}
					}
				}
			}
			for i, s := range stores {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				shard := layout.Shards[i]
				var err error
				stores[i], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(i), layout.CacheMiB/n, q.options.Policy)
				if err != nil {
					t.Fatal(err)
				}
				q.backends[i] = &SpinePageBackend{Store: stores[i]}
			}
			for _, event := range events {
				node := int(layout.Owners[RepeatedFamilyBucket(event.FamilyID)])
				before := stores[node].syncCommits.Load()
				state, replay, err := q.ApplyRepeatedOwnerEvent(ctx, event)
				if err != nil || !replay || stores[node].syncCommits.Load() != before || state.SupportSites != 3 {
					t.Fatal("replay did not recover stable state without writes", err)
				}
			}
		})
	}
}

func TestRepeatedOwnerDoesNotGrantSubdomainSiteCredit(t *testing.T) {
	for _, base := range []string{"service.test", strings.Repeat("a", 56) + ".onion"} {
		t.Run(base, func(t *testing.T) {
			ctx := context.Background()
			q, _, _, _ := ownerEventQueue(t, 4)
			settings := repetition.Default()
			p := ownerEventProfile("one."+base, 0, 1)
			fid := repetition.ProfileFamilyID(p)
			for i := 0; i < 20; i++ {
				p := ownerEventProfile(fmt.Sprintf("sub-%d.%s", i, base), 0, int64(i+1))
				event := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: fid, Settings: settings, Profile: p}
				state, _, err := q.ApplyRepeatedOwnerEvent(ctx, event)
				if err != nil {
					t.Fatal(err)
				}
				if state.SupportSites != 1 || state.Sites != 1 || state.Confirmed {
					t.Fatal("subdomains received independent site credit", state.Family)
				}
			}
		})
	}
}

func TestRepeatedOwnerFailureBoundariesDoNotLoseOrDuplicateEvents(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint(afterCommit), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, policy := ownerEventQueue(t, 4)
			p := ownerEventProfile("site.test", 0, 1)
			event := codec.RepeatedOwnerEvent{Identity: "delivery", FamilyID: repetition.ProfileFamilyID(p), Settings: repetition.Default(), Profile: p}
			node := int(layout.Owners[RepeatedFamilyBucket(event.FamilyID)])
			s := stores[node]
			failure := errors.New("controlled owner sync boundary fault")
			s.commitBatch = func(batch *pebble.Batch) error {
				if afterCommit {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, event); !errors.Is(err, failure) {
				t.Fatal("fault was missed", err)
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
			state, replay, err := q.ApplyRepeatedOwnerEvent(ctx, event)
			if err != nil || state.Observations != 1 || replay != afterCommit {
				t.Fatal("event recovery lost or duplicated input", replay, err)
			}
			rows, err := stores[node].ReportEffects(ctx, 0, 128)
			if err != nil || len(rows) != 1 || len(rows[0].Repeated) != 1 {
				t.Fatal("event and report did not share commit", err)
			}
		})
	}
}

func TestRepeatedOwnerOneBlockedPhysicalWriterDoesNotBlockAnother(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, _ := ownerEventQueue(t, 2)
	settings := repetition.Default()
	first := ownerEventProfile("first.test", 0, 1)
	firstID := repetition.ProfileFamilyID(first)
	node := int(layout.Owners[RepeatedFamilyBucket(firstID)])
	var second repetition.Profile
	for seed := uint64(1); seed < 4096; seed++ {
		p := ownerEventProfile("second.test", seed*100, 1)
		if int(layout.Owners[RepeatedFamilyBucket(repetition.ProfileFamilyID(p))]) != node {
			second = p
			break
		}
	}
	if second.URI == "" {
		t.Fatal("no independent owner fixture")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	stores[node].commitBatch = func(b *pebble.Batch) error { close(entered); <-release; return b.Commit(pebble.Sync) }
	firstDone := make(chan error, 1)
	go func() {
		_, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "first", FamilyID: firstID, Settings: settings, Profile: first})
		firstDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first owner did not reach commit")
	}
	secondDone := make(chan error, 1)
	go func() {
		_, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "second", FamilyID: repetition.ProfileFamilyID(second), Settings: settings, Profile: second})
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("independent shard waited for blocked owner")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestRepeatedOwnerInputAndOutputDoNotAliasCommittedState(t *testing.T) {
	ctx := context.Background()
	q, _, _, _ := ownerEventQueue(t, 2)
	p := ownerEventProfile("site.test", 0, 1)
	event := codec.RepeatedOwnerEvent{Identity: "delivery", FamilyID: repetition.ProfileFamilyID(p), Settings: repetition.Default(), Profile: p}
	raw, _ := json.Marshal(event)
	var saved codec.RepeatedOwnerEvent
	json.Unmarshal(raw, &saved)
	state, _, err := q.ApplyRepeatedOwnerEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	event.Profile.Structure[0] = 999
	state.Prototype.Structure[0] = 888
	state, replay, err := q.ApplyRepeatedOwnerEvent(ctx, saved)
	if err != nil || !replay || state.Prototype.Structure[0] != 1 {
		t.Fatal("caller mutation changed committed state", err)
	}
}

func TestRepeatedOwnerLookupMatchesVariantsAcrossAllShardCounts(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			q, _, _, _ := ownerEventQueue(t, n)
			settings := repetition.Default()
			first := ownerEventProfile("first.test", 0, 1)
			id := repetition.ProfileFamilyID(first)
			if found, err := q.MatchRepeatedOwner(ctx, first, settings); err != nil || found.FamilyID != "" || found.Limited {
				t.Fatal("empty lookup did not remain empty", err)
			}
			for i, host := range []string{"first.test", "second.test", "third.test"} {
				p := ownerEventProfile(host, 0, int64(i+1))
				if i > 0 {
					p.Structure[i-1] = uint64(900000 + i)
				}
				if i > 0 {
					found, err := q.MatchRepeatedOwner(ctx, p, settings)
					if err != nil || found.FamilyID != id || found.Limited {
						t.Fatal("variant did not find family through distributed index", found, err)
					}
				}
				state, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: id, Settings: settings, Profile: p})
				if err != nil {
					t.Fatal(err)
				}
				if i == 2 && (!state.Confirmed || state.SupportSites != 3) {
					t.Fatal("variants were split into unconfirmed families", state.Family)
				}
			}
			independent := ownerEventProfile("independent.test", 0, 10)
			independent.Text = trap.HashVector{101, 102, 103, 104, 105, 106, 107}
			if found, err := q.MatchRepeatedOwner(ctx, independent, settings); err != nil || found.FamilyID != "" {
				t.Fatal("shared structure grouped independent text", found, err)
			}
		})
	}
}

func TestRepeatedOwnerLookupBudgetIsGlobal(t *testing.T) {
	ctx := context.Background()
	q, _, _, _ := ownerEventQueue(t, 8)
	settings := repetition.Default()
	var last repetition.Profile
	for i := 0; i < 129; i++ {
		p := ownerEventProfile(fmt.Sprintf("site-%d.test", i), 0, int64(i+1))
		p.Text = trap.HashVector{uint64(i*100 + 1), uint64(i*100 + 2), uint64(i*100 + 3), uint64(i*100 + 4), uint64(i*100 + 5), uint64(i*100 + 6)}
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p}); err != nil {
			t.Fatal(err)
		}
		last = p
	}
	found, err := q.MatchRepeatedOwner(ctx, last, settings)
	if err != nil || !found.Limited || found.FamilyID != "" || found.Candidates > 128 {
		t.Fatal("candidate budget multiplied with shard count or returned false coverage", found, err)
	}
	commitRepeatedFixtureSource(t, q, codec.RepeatedOwnerEvent{Identity: "128", FamilyID: repetition.ProfileFamilyID(last), Settings: settings, Profile: last})
	if step, ack, err := q.ReconcileRepeatedOwnerPending(ctx, repetition.ProfileFamilyID(last), settings); err != nil || ack || !step.Limited || step.Cursor != "" {
		t.Fatal("limited lookup advanced reconciliation coverage", step, ack, err)
	}
}

func TestRepeatedOwnerPurgeIncludesProfilesReceiptsAndLookup(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 4)
	settings := repetition.Default()
	p := ownerEventProfile("blocked.test", 0, 1)
	fid := repetition.ProfileFamilyID(p)
	for i, host := range []string{"blocked.test", "safe.test", "other.test"} {
		event := codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: fid, Settings: settings, Profile: ownerEventProfile(host, 0, int64(i+1))}
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
		commitRepeatedFixtureSource(t, q, event)
	}
	work := Work{URL: "https://unrelated.test/", Origin: "https://unrelated.test", Site: "unrelated.test"}
	urlNode := layout.Owner(work.Site)
	if _, err := stores[urlNode].AppendUniform(ctx, "unrelated", []Work{work}); err != nil {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, ack, err := q.ReconcileRepeatedOwnerPending(ctx, fid, settings); err == nil || ack {
		t.Fatal("blocked source advanced reconciliation", err)
	}
	if err := q.cleanNativeMetadata(ctx, match, true); err != nil {
		t.Fatal("new evidence did not join cleanup", err)
	}
	if step, ack, err := q.ReconcileRepeatedOwnerPending(ctx, fid, settings); err != nil || ack || !step.Done {
		t.Fatal("purge retained or recreated reconciliation job", step, ack, err)
	}
	if err := q.cleanNativeMetadata(ctx, match, false); err != nil {
		t.Fatal("new evidence verification failed", err)
	}
	if pending, _, _, _ := stores[urlNode].Counts(); pending != 1 {
		t.Fatal("metadata purge changed unrelated URL work", pending)
	}
	if found, err := q.MatchRepeatedOwner(ctx, ownerEventProfile("safe.test", 0, 4), settings); err != nil || found.FamilyID != "" || found.Candidates != 0 {
		t.Fatal("purged family still occupied bounded lookup", found, err)
	}
	if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "blocked-replay", FamilyID: fid, Settings: settings, Profile: p}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked source recreated metadata", err)
	}
	state, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: "new-safe", FamilyID: fid, Settings: settings, Profile: ownerEventProfile("safe.test", 0, 5)})
	if err != nil || state.Sites != 1 || state.Confirmed {
		t.Fatal("recreated family received stale membership credit", state.Family, err)
	}
}

func TestRepeatedOwnerMovementPreservesEventsAndPostMoveWork(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 4)
	p := ownerEventProfile("first.test", 0, 1)
	fid := repetition.ProfileFamilyID(p)
	settings := repetition.Default()
	for i, host := range []string{"first.test", "second.test", "third.test"} {
		if _, _, err := q.ApplyRepeatedOwnerEvent(ctx, codec.RepeatedOwnerEvent{Identity: fmt.Sprint(i), FamilyID: fid, Settings: settings, Profile: ownerEventProfile(host, 0, int64(i+1))}); err != nil {
			t.Fatal(err)
		}
	}
	node := int(layout.Owners[RepeatedFamilyBucket(fid)])
	source := stores[node]
	before := spineMovementDigest(t, source)
	h, err := source.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exported := filepath.Join(t.TempDir(), "export")
	if err := source.ExportFrozen(ctx, exported, h); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, exported, "new-owner", h, layout.CacheMiB/4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if got := spineMovementDigest(t, moved); got != before {
		moved.Close()
		t.Fatal("movement changed event state")
	}
	next, err := layout.Moved(layout.Revision, layout.Shards[node].ID, exported, "new-owner")
	if err != nil {
		moved.Close()
		t.Fatal(err)
	}
	if err := WriteLayout(filepath.Join(t.TempDir(), "ownership.json"), next); err != nil {
		moved.Close()
		t.Fatal(err)
	}
	stores[node] = moved
	q.backends[node] = &SpinePageBackend{Store: moved}
	q.ReadyQueue.options.Layout = &next
	defer source.Close()
	event := codec.RepeatedOwnerEvent{Identity: "after-move", FamilyID: fid, Settings: settings, Profile: ownerEventProfile("fourth.test", 0, 4)}
	if _, _, err := source.ApplyRepeatedOwnerEvent(ctx, event); !errors.Is(err, ErrFenced) {
		t.Fatal("old event owner accepted writes", err)
	}
	state, _, err := q.ApplyRepeatedOwnerEvent(ctx, event)
	if err != nil || state.SupportSites != 4 {
		t.Fatal("new owner did not preserve evidence", err)
	}
	after := spineMovementDigest(t, moved)
	if err := moved.Close(); err != nil {
		t.Fatal(err)
	}
	stores[node] = nil
	moved, err = AdoptFrozenSpineStore(ctx, exported, "new-owner", h, next.CacheMiB/4, policy)
	if err != nil {
		t.Fatal(err)
	}
	stores[node] = moved
	q.backends[node] = &SpinePageBackend{Store: moved}
	if got := spineMovementDigest(t, moved); got != after {
		t.Fatal("adoption replay lost post-movement events")
	}
	beforeSync := moved.syncCommits.Load()
	if state, replay, err := q.ApplyRepeatedOwnerEvent(ctx, event); err != nil || !replay || state.Observations != 4 || moved.syncCommits.Load() != beforeSync {
		t.Fatal("post-move replay duplicated event", err)
	}
}

func TestRepeatedOwnerLateQuarantineCannotPublishPreparedState(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 2)
	p := ownerEventProfile("late.test", 0, 1)
	event := codec.RepeatedOwnerEvent{Identity: "late", FamilyID: repetition.ProfileFamilyID(p), Settings: repetition.Default(), Profile: p}
	node := int(layout.Owners[RepeatedFamilyBucket(event.FamilyID)])
	s := stores[node]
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
	go func() { _, _, err := q.ApplyRepeatedOwnerEvent(ctx, event); result <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for len(s.writes) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(s.writes) == 0 {
		t.Fatal("event did not reach owner mailbox")
	}
	if _, err := policy.Trigger(p.URI, "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	close(release)
	if err := <-blocker; err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, protection.ErrBlocked) && !errors.Is(err, protection.ErrChanged) {
		t.Fatal("late quarantine did not reject event", err)
	}
	if s.failure.Load() != nil || s.syncCommits.Load() != 0 {
		t.Fatal("late rejection poisoned owner or committed data")
	}
	if rows, err := s.ReportEffects(ctx, 0, 128); err != nil || len(rows) != 0 {
		t.Fatal("rejected family projection was published", err)
	}
}
