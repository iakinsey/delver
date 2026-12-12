package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedSourceSiteOwnershipAndAtomicReport(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, _ := ownerEventQueue(t, n)
			settings := repetition.Default()
			settings.SiteWindow = 3
			p := ownerEventProfile("a.example.test", 0, 1)
			event := codec.RepeatedSourceEvent{Identity: "first", FamilyID: strings.Repeat("f", 64), Settings: settings, Profile: p}
			node := layout.Owner(p.Site)
			state, replay, err := q.ApplyRepeatedSourceEvent(ctx, event)
			if err != nil || replay || state.Samples != 1 || state.Site != "example.test" {
				t.Fatal("source owner failed", state, replay, err)
			}
			for i, s := range stores {
				want := int64(0)
				if i == node {
					want = 1
				}
				if s.syncCommits.Load() != want {
					t.Fatal("source event wrote another shard", i, s.syncCommits.Load())
				}
			}
			if n > 1 {
				if _, _, err := stores[(node+1)%n].ApplyRepeatedSourceEvent(ctx, event); !errors.Is(err, ErrFenced) {
					t.Fatal("wrong source owner accepted write", err)
				}
			}
			event.FamilyID = strings.Repeat("0", 64)
			state, _, err = q.ApplyRepeatedSourceEvent(ctx, event)
			if err != nil || state.Samples != 1 || state.Family != event.FamilyID {
				t.Fatal("convergence lost source assignment", state, err)
			}
			before := stores[node].syncCommits.Load()
			state, replay, err = q.ApplyRepeatedSourceEvent(ctx, event)
			if err != nil || !replay || state.Samples != 1 || stores[node].syncCommits.Load() != before {
				t.Fatal("source replay committed again", replay, err)
			}
			rows, err := stores[node].ReportEffects(ctx, 0, 128)
			if err != nil || len(rows) != 2 || len(rows[1].Repeated) != 1 || len(rows[1].Repeated[0].Hosts) != 1 || rows[1].Repeated[0].Hosts[0].Host != "a.example.test" || rows[1].Repeated[0].Hosts[0].Family != event.FamilyID {
				t.Fatal("source assignment and report diverged", rows, err)
			}
			// Family metadata and site metadata can live on different physical owners.
			// Every sibling delivery still shares the same bounded canonical window.
			for i := 0; i < 10; i++ {
				p := ownerEventProfile(fmt.Sprintf("sibling-%d.example.test", i), 0, int64(i+2))
				state, _, err = q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: fmt.Sprint(i), FamilyID: event.FamilyID, Settings: settings, Profile: p})
				if err != nil || state.Samples > 3 || state.Site != "example.test" {
					t.Fatal("sibling multiplied canonical window", state, err)
				}
			}
		})
	}
}

func TestRepeatedSourceCrashAndLostAcknowledgment(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		t.Run(fmt.Sprint(afterCommit), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, policy := ownerEventQueue(t, 4)
			p := ownerEventProfile("source.test", 0, 1)
			event := codec.RepeatedSourceEvent{Identity: "source-delivery", FamilyID: repetition.ProfileFamilyID(p), Settings: repetition.Default(), Profile: p}
			node := layout.Owner(p.Site)
			failure := errors.New("controlled source commit boundary fault")
			stores[node].commitBatch = func(batch *pebble.Batch) error {
				if afterCommit {
					if err := batch.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			if _, _, err := q.ApplyRepeatedSourceEvent(ctx, event); !errors.Is(err, failure) {
				t.Fatal("source fault not exercised", err)
			}
			if err := stores[node].Close(); err != nil {
				t.Fatal(err)
			}
			shard := layout.Shards[node]
			var err error
			stores[node], err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/4, policy)
			if err != nil {
				t.Fatal(err)
			}
			q.backends[node] = &SpinePageBackend{Store: stores[node]}
			state, replay, err := q.ApplyRepeatedSourceEvent(ctx, event)
			if err != nil || replay != afterCommit || state.Samples != 1 {
				t.Fatal("source recovery lost or duplicated work", state, replay, err)
			}
			rows, err := stores[node].ReportEffects(ctx, 0, 128)
			if err != nil || len(rows) != 1 {
				t.Fatal("source report boundary diverged", rows, err)
			}
		})
	}
}

func TestRepeatedSourcePurgePreservesUnrelatedWindows(t *testing.T) {
	ctx := context.Background()
	q, _, _, policy := ownerEventQueue(t, 4)
	settings := repetition.Default()
	for i, host := range []string{"blocked.test", "unrelated.test"} {
		p := ownerEventProfile(host, 0, int64(i+1))
		if _, _, err := q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: host, FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if err := q.cleanNativeMetadata(ctx, match, true); err != nil {
		t.Fatal("source metadata purge failed", err)
	}
	if err := q.cleanNativeMetadata(ctx, match, false); err != nil {
		t.Fatal("source metadata verification failed", err)
	}
	p := ownerEventProfile("blocked.test", 0, 1)
	if _, _, err := q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: "blocked.test", FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("source receipt resurrected blocked state", err)
	}
	p = ownerEventProfile("unrelated.test", 0, 2)
	state, replay, err := q.ApplyRepeatedSourceEvent(ctx, codec.RepeatedSourceEvent{Identity: "unrelated.test", FamilyID: repetition.ProfileFamilyID(p), Settings: settings, Profile: p})
	if err != nil || !replay || state.Samples != 1 {
		t.Fatal("purge changed unrelated source window", state, replay, err)
	}
}

func TestRepeatedSourceMovementPreservesRoutingAndPostMoveReceipts(t *testing.T) {
	ctx := context.Background()
	q, stores, layout, policy := ownerEventQueue(t, 4)
	p := ownerEventProfile("source-move.test", 0, 1)
	event := codec.RepeatedSourceEvent{Identity: "before", FamilyID: repetition.ProfileFamilyID(p), Settings: repetition.Default(), Profile: p, AdmissionRepeated: true}
	if _, _, err := q.ApplyRepeatedSourceEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	node := layout.Owner(p.Site)
	original := stores[node]
	view, err := original.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	format, err := original.preparedURLValue(view, []byte("format"))
	view.reader.release()
	if err != nil || string(format) != "resident-spine-16" {
		t.Fatal("source ownership lacks format fence", string(format), err)
	}
	before := spineMovementDigest(t, original)
	handoff, err := original.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exported := filepath.Join(t.TempDir(), "source-export")
	if err := original.ExportFrozen(ctx, exported, handoff); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, exported, "new-source-owner", handoff, layout.CacheMiB/4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if spineMovementDigest(t, moved) != before {
		moved.Close()
		t.Fatal("movement changed source metadata")
	}
	next, err := layout.Moved(layout.Revision, layout.Shards[node].ID, exported, "new-source-owner")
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
	q.options.Layout = &next
	defer original.Close()
	event.Identity = "after"
	event.Profile.Timestamp++
	if _, _, err := original.ApplyRepeatedSourceEvent(ctx, event); !errors.Is(err, ErrFenced) {
		t.Fatal("stale source owner accepted assignment", err)
	}
	state, _, err := q.ApplyRepeatedSourceEvent(ctx, event)
	if err != nil || state.Samples != 2 {
		t.Fatal("moved source lost window", state, err)
	}
	after := spineMovementDigest(t, moved)
	if err := moved.Close(); err != nil {
		t.Fatal(err)
	}
	stores[node] = nil
	moved, err = AdoptFrozenSpineStore(ctx, exported, "new-source-owner", handoff, next.CacheMiB/4, policy)
	if err != nil {
		t.Fatal(err)
	}
	stores[node] = moved
	q.backends[node] = &SpinePageBackend{Store: moved}
	if spineMovementDigest(t, moved) != after {
		t.Fatal("re-adoption lost post-movement source updates")
	}
	state, replay, err := q.ApplyRepeatedSourceEvent(ctx, event)
	if err != nil || !replay || state.Samples != 2 {
		t.Fatal("moved source receipt replay changed state", state, replay, err)
	}
}
