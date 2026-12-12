package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

func TestSpineReportSourcesBoundedWholePassAndRotatingProgress(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	receiver, e := report.Open(filepath.Join(root, "receiver.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	var sources []SpineReportSource
	for i := 0; i < 4; i++ {
		store, e := OpenSpineStore(filepath.Join(root, fmt.Sprintf("owner-%d", i)), fmt.Sprintf("owner-%d", i), allTestBuckets(), 4, policy)
		if e != nil {
			t.Fatal(e)
		}
		defer store.Close()
		sources = append(sources, SpineReportSource{Store: store, Source: fmt.Sprintf("native/%d", i)})
		for j := 0; j < 3; j++ {
			edges := make([]report.URL, 128)
			for k := range edges {
				edges[k] = report.URL{URI: fmt.Sprintf("http://site%d.test/%d/%d", i, j, k)}
			}
			if _, e = store.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprintf("input-%d", j), Edges: edges}); e != nil {
				t.Fatal(e)
			}
		}
	}
	debt := uint64(1)
	for passes := 0; debt > 0 && passes < 12; passes++ {
		debt, e = ProjectReportSourcesPass(ctx, receiver, sources)
		if e != nil {
			t.Fatal(e)
		}
		if passes == 0 {
			var decoded int64
			for _, source := range sources {
				decoded += source.Store.projectionDecodedRows.Load()
			}
			if decoded != 512 {
				t.Fatal("whole-pass bound decoded unused shard prefixes", decoded)
			}
		}
		sources = append(sources[1:], sources[0])
	}
	if debt != 0 {
		t.Fatal("bounded projection failed to make progress", debt)
	}
	counts, e := receiver.Counts(ctx)
	if e != nil || counts.Known != 4*3*128 {
		t.Fatal(counts, e)
	}
	for _, source := range sources {
		if n, e := receiver.ReportSourceCheckpoint(ctx, source.Source); e != nil || n != 3 {
			t.Fatal(n, e)
		}
	}
}

func TestSpineSharedProjectionSurvivesPartialRetirementFailure(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	receiver, e := report.Open(filepath.Join(root, "receiver.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	sources := make([]SpineReportSource, 2)
	open := func(i int) *SpineStore {
		s, e := OpenSpineStore(filepath.Join(root, fmt.Sprintf("owner-%d", i)), fmt.Sprintf("owner-%d", i), allTestBuckets(), 4, policy)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	for i := range sources {
		sources[i] = SpineReportSource{Store: open(i), Source: fmt.Sprintf("native/%d", i)}
		defer func(i int) { sources[i].Store.Close() }(i)
		if _, e = sources[i].Store.CommitEffects(ctx, NativeEffects{Identity: "input", Visited: []string{fmt.Sprintf("http://site%d.test/", i)}}); e != nil {
			t.Fatal(e)
		}
	}
	// The first pass commits receiver metadata; the next pass reclaims that
	// already durable prefix, concurrently with any newer projection.
	if debt, err := ProjectReportSourcesPass(ctx, receiver, sources); err != nil || debt != 2 {
		t.Fatal(debt, err)
	}
	sources[1].Store.retireBatch = func(*pebble.Batch) error { return errors.New("controlled GC failure") }
	if _, e = ProjectReportSourcesPass(ctx, receiver, sources); e == nil {
		t.Fatal("GC failure hidden")
	}
	for i, source := range sources {
		if n, e := receiver.ReportSourceCheckpoint(ctx, source.Source); e != nil || n != 1 {
			t.Fatal("receiver not durable before retirement", n, e)
		}
		if e = source.Store.Close(); e != nil {
			t.Fatal(e)
		}
		sources[i].Store = open(i)
	}
	debt, e := ProjectReportSourcesPass(ctx, receiver, sources)
	if e != nil || debt != 0 {
		t.Fatal(debt, e)
	}
	counts, e := receiver.Counts(ctx)
	if e != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal(counts, e)
	}
}
