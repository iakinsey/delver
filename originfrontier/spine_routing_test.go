package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func TestSpineRoutingPurgeAndMovementIncludePendingOutbox(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	input := NativeEffects{Identity: "source", Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{{Target: "target-shard", Work: []Work{
		{URL: "http://drop.test/a", Origin: "http://drop.test", Site: "drop.test"},
		{URL: "http://keep.test/a", Origin: "http://keep.test", Site: "keep.test", Source: "http://drop.test/ref"},
	}, Edges: []report.URL{{URI: "http://keep.test/a", Origin: "http://drop.test/ref"}, {URI: "http://drop.test/a"}}}}}}
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	if view := s.view.Load(); view.RoutingWork != 2 || view.RoutingEdges != 2 || view.RoutingTracked != 1 {
		t.Fatal("source commit lost pending work accounting")
	}
	if _, err = policy.Trigger("http://drop.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "drop.test") }
	if _, _, _, err = s.CleanupRouting(ctx, 0, match, false); err == nil {
		t.Fatal("verification ignored durable discoveries")
	}
	if _, _, _, err = s.CleanupRouting(ctx, 0, match, true); err != nil {
		t.Fatal(err)
	}
	if view := s.view.Load(); view.RoutingWork != 1 || view.RoutingEdges != 1 || view.RoutingTracked != 1 {
		t.Fatal("purge changed work without updating its accounting")
	}
	parts, err := s.RoutingParts(ctx, 0, 128)
	if err != nil || len(parts) != 1 || len(parts[0].Work) != 1 || parts[0].Work[0].Source != "" || len(parts[0].Edges) != 1 || parts[0].Edges[0].Origin != "" {
		t.Fatal(parts, err)
	}
	if _, _, _, err = s.CleanupRouting(ctx, 0, match, false); err != nil {
		t.Fatal(err)
	}
	handoff, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "moved")
	if err = s.ExportFrozen(ctx, path, handoff); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, path, "new-owner", handoff, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	restored, err := moved.RoutingParts(ctx, 0, 128)
	if err != nil || len(restored) != 1 || restored[0].Sequence != parts[0].Sequence || moved.view.Load().RoutingRecords != 1 {
		t.Fatal(restored, err)
	}
	if err = s.RetireRouting(ctx, []uint64{parts[0].Sequence}); !errors.Is(err, ErrFenced) {
		t.Fatal("old owner accepted routing retirement", err)
	}
	if err = moved.RetireRouting(ctx, []uint64{parts[0].Sequence}); err != nil {
		t.Fatal(err)
	}
	if moved.view.Load().RoutingRecords != 0 {
		t.Fatal("routing debt survived durable target retirement")
	}
	if view := moved.view.Load(); view.RoutingWork != 0 || view.RoutingEdges != 0 || view.RoutingTracked != 0 {
		t.Fatal("moved shard retained retired work accounting")
	}
}

func TestSpineRoutingTargetIndexSkipsForeignBacklogAndPurgesAtomically(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var inputs []NativeEffects
	for i := 0; i < 101; i++ {
		target, uri, origin, canonical := "foreign-owner", fmt.Sprintf("http://foreign.test/%d", i), "http://foreign.test", "foreign.test"
		if i == 100 {
			target, uri, origin, canonical = "wanted-owner", "http://keep.test/", "http://keep.test", "keep.test"
		}
		inputs = append(inputs, NativeEffects{Identity: fmt.Sprint("source-", i), Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{{Target: target, Work: []Work{{URL: uri, Origin: origin, Site: canonical}}}}}})
	}
	if _, err = s.CommitEffectsBatch(ctx, inputs); err != nil {
		t.Fatal(err)
	}
	parts, err := s.RoutingPartsForTarget(ctx, "wanted-owner", 0, 128)
	if err != nil || len(parts) != 1 || parts[0].Work[0].URL != "http://keep.test/" || s.routingPartsDecoded.Load() != 1 {
		t.Fatal("selection decoded the foreign prefix", parts, err, s.routingPartsDecoded.Load())
	}
	match := func(raw string) bool { return strings.Contains(raw, "foreign.test") }
	if _, n, done, err := s.CleanupRouting(ctx, 0, match, true); err != nil || n != 101 || !done {
		t.Fatal(n, done, err)
	}
	if found, err := s.hasRoutingTarget(ctx, "foreign-owner"); err != nil || found {
		t.Fatal("purge left routing index references", found, err)
	}
	if found, err := s.hasRoutingTarget(ctx, "wanted-owner"); err != nil || !found || s.view.Load().RoutingRecords != 1 {
		t.Fatal("purge removed independent destination", found, err)
	}
	if err = s.RetireRouting(ctx, []uint64{parts[0].Sequence}); err != nil {
		t.Fatal(err)
	}
	if found, err := s.hasRoutingTarget(ctx, "wanted-owner"); err != nil || found || s.view.Load().RoutingRecords != 0 {
		t.Fatal("retirement left an indexed delivery", found, err)
	}
	if _, err = s.CommitEffectsBatch(ctx, []NativeEffects{{Identity: "new-source", Routing: &NativeRouting{Source: "http://source.test/new", Parts: []RoutingPart{{Target: "wanted-owner", Work: []Work{{URL: "http://keep.test/new", Origin: "http://keep.test", Site: "keep.test"}}}}}}}); err != nil {
		t.Fatal(err)
	}
	if found, err := s.hasRoutingTarget(ctx, "wanted-owner"); err != nil || !found {
		t.Fatal("empty outbox suppressed newly committed work", found, err)
	}
}

func TestSpineRoutingReadKeepsBoundedWorkAndMetadataPrefixes(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var inputs []NativeEffects
	for i := 0; i < 6; i++ {
		part := RoutingPart{Target: "metadata"}
		for j := 0; j < 100; j++ {
			part.Edges = append(part.Edges, report.URL{URI: fmt.Sprintf("http://site.test/%d/%d", i, j)})
		}
		inputs = append(inputs, NativeEffects{Identity: fmt.Sprint("metadata-", i), Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{part}}})
	}
	// Source commits obey the same 512-row transaction budget.
	if _, err = s.CommitEffectsBatch(ctx, inputs[:5]); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, inputs[5]); err != nil {
		t.Fatal(err)
	}
	parts, err := s.RoutingPartsForTarget(ctx, "metadata", 0, 128)
	if err != nil || len(parts) != 1 {
		t.Fatal("metadata routing read exceeded its retained prefix budget", len(parts), err)
	}
	for i := 0; i < 3; i++ {
		part := RoutingPart{Target: "work"}
		count := 64
		if i == 2 {
			count = 1
		}
		for j := 0; j < count; j++ {
			part.Work = append(part.Work, Work{URL: fmt.Sprintf("http://site.test/%d/%d", i, j), Origin: "http://site.test", Site: "site.test"})
		}
		if _, err = s.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprint("work-", i), Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{part}}}); err != nil {
			t.Fatal(err)
		}
	}
	parts, err = s.RoutingPartsForTarget(ctx, "work", 0, 128)
	if err != nil || len(parts) != 2 || len(parts[0].Work)+len(parts[1].Work) != 128 {
		t.Fatal("work budget was enlarged with metadata budget", len(parts), err)
	}
}

func TestSpineRoutingSourceSyncFailurePublishesNothing(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	failure := errors.New("injected source sync failure")
	s.commitBatch = func(*pebble.Batch) error { return failure }
	input := NativeEffects{Identity: "source", Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{{Target: "destination", Work: []Work{{URL: "http://target.test/a", Origin: "http://target.test", Site: "target.test"}}}}}}
	if _, err = s.CommitEffects(ctx, input); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	parts, err := s.RoutingParts(ctx, 0, 128)
	if err != nil || len(parts) != 0 || s.view.Load().RoutingRecords != 0 {
		t.Fatal("unsynced source was acknowledged or published", parts, err)
	}
	if view := s.view.Load(); view.RoutingWork != 0 || view.RoutingEdges != 0 || view.RoutingTracked != 0 {
		t.Fatal("failed source commit published work accounting")
	}
}

func TestSpineRoutingCompositeCommitPreservesFormatFenceAndEmptyCleanupDoesNotSync(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	before := s.syncCommits.Load()
	if _, _, done, err := s.CleanupRouting(ctx, 0, func(string) bool { return false }, true); err != nil || !done || s.syncCommits.Load() != before {
		t.Fatal("empty routing namespace issued a sync", done, err)
	}
	staged := NativeEffects{Identity: "source", Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{{Target: "destination", Work: []Work{{URL: "http://target.test/a", Origin: "http://target.test", Site: "target.test"}}}}}}
	plain := NativeEffects{Identity: "plain", Edges: []report.URL{{URI: "http://target.test/b"}}}
	if _, err = s.CommitEffectsBatch(ctx, []NativeEffects{staged, plain}); err != nil {
		t.Fatal(err)
	}
	raw, closer, err := s.db.Get([]byte("format"))
	if err != nil {
		t.Fatal(err)
	}
	format := string(raw)
	closer.Close()
	if format != "resident-spine-19" {
		t.Fatal("later plain effect downgraded source-routing fence", format)
	}
	if s.view.Load().RoutingRecords != 1 {
		t.Fatal("composite commit lost pending routing debt")
	}
}
