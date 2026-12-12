package originfrontier

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func TestSpineProjectionCleanupSanitizesWithoutLosingUnrelatedWork(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	b := &SpinePageBackend{Store: s}
	effect, e := s.CommitEffects(ctx, NativeEffects{Identity: "mixed", Work: []Work{{URL: "http://keep.test/a", Origin: "http://keep.test", Site: "keep.test"}}, Edges: []report.URL{{URI: "http://drop.test/a"}, {URI: "http://keep.test/a", Origin: "http://drop.test/ref"}}, Visited: []string{"http://drop.test/a", "http://keep.test/a"}, Record: &report.SavedRecord{Key: "keep-record", URI: "http://keep.test/a", Host: "keep.test", Title: "reference http://drop.test/title", Redirect: "http://drop.test/redirect"}})
	if e != nil {
		t.Fatal(e)
	}
	match := func(raw string) bool { u, e := url.Parse(raw); return e == nil && u.Hostname() == "drop.test" }
	if _, _, _, e = b.CleanupMetadata(ctx, 0, match, false); e == nil {
		t.Fatal("verification missed matching projection")
	}
	cursor, n, done, e := b.CleanupMetadata(ctx, 0, match, true)
	if e != nil || cursor != effect.Sequence || n != 1 || !done {
		t.Fatal(cursor, n, done, e)
	}
	rows, e := s.ReportEffects(ctx, 0, 128)
	if e != nil || len(rows) != 1 || len(rows[0].Edges) != 1 || rows[0].Edges[0].URI != "http://keep.test/a" || rows[0].Edges[0].Origin != "" || len(rows[0].Visited) != 1 || rows[0].Record.Title != "" || rows[0].Record.Redirect != "" {
		t.Fatal(rows, e)
	}
	pending, _, _, _ := s.Counts()
	if pending != 1 {
		t.Fatal("unrelated pending work lost")
	}
	before := s.writesCount.Load()
	if _, _, _, e = b.CleanupMetadata(ctx, 0, match, false); e != nil {
		t.Fatal(e)
	}
	if s.writesCount.Load() != before {
		t.Fatal("verification modified metadata")
	}
	syncs, gcs := s.syncCommits.Load(), s.retirementCommits.Load()
	if _, _, done, e = b.CleanupMetadata(ctx, cursor, match, true); e != nil || !done {
		t.Fatal(done, e)
	}
	if s.syncCommits.Load() != syncs+1 || s.retirementCommits.Load() != gcs {
		t.Fatal("projection purge fence not synchronous")
	}
	// The policy's permanent fence still rejects replay of the original mixed
	// effect; sanitizing its projection cannot resurrect blocked references.
	if _, e = policy.Trigger("http://drop.test/", "synthetic", "crawl", "run", 0); e != protection.ErrBlocked {
		t.Fatal(e)
	}
	if _, e = s.CommitEffects(ctx, NativeEffects{Identity: "late", Visited: []string{"http://drop.test/a"}}); e != protection.ErrBlocked {
		t.Fatal(e)
	}
}

func TestSpineProjectionCleanupBoundedCursorSurvivesDeletionAndRestart(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	b := &SpinePageBackend{Store: s}
	for i := 0; i < 129; i++ {
		if _, e = s.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprintf("event-%d", i), Visited: []string{"http://drop.test/a"}}); e != nil {
			t.Fatal(e)
		}
	}
	cursor, n, done, e := b.CleanupMetadata(ctx, 0, func(string) bool { return true }, true)
	if e != nil || n != 128 || done {
		t.Fatal(cursor, n, done, e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	b.Store = s
	_, n, done, e = b.CleanupMetadata(ctx, cursor, func(string) bool { return true }, true)
	if e != nil || n != 1 || !done {
		t.Fatal(n, done, e)
	}
	rows, e := s.ReportEffects(ctx, 0, 128)
	if e != nil || len(rows) != 0 {
		t.Fatal(rows, e)
	}
}
