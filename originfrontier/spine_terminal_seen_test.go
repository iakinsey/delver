package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/report"
)

func TestFailedAttemptRemainsDeduplicatedWithoutVisitedAccounting(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	uri := "http://failed.test/page"
	input := NativeEffects{Identity: "failed-delivery", AccountURLs: true, Record: &report.SavedRecord{Key: "delivery", URI: uri, Host: "failed.test", Outcome: "failed"}}
	effect, err := s.CommitEffects(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(effect.URLChanges) != 1 || effect.URLChanges[0].Visited || !effect.URLChanges[0].Known {
		t.Fatal("failure changed visited projection", effect.URLChanges)
	}
	check := func(cold bool) {
		t.Helper()
		view, e := s.acquireSpineView(true)
		if e != nil {
			t.Fatal(e)
		}
		defer view.reader.release()
		raw, c, e := view.reader.Get(nativeURLKey(uri))
		if e != nil {
			t.Fatal(e)
		}
		var row nativeURLReceipt
		e = json.Unmarshal(raw, &row)
		c.Close()
		if e != nil || !row.TerminalSeen || row.Responded || row.VisitedAt != 0 {
			t.Fatal("terminal/visited identities conflated", row, e)
		}
		q := &PagedQueue{}
		got := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: uri}})
		if got.err != nil || got.keep {
			t.Fatal("failed delivery became fresh after cache/restart", cold, got)
		}
		novel := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: "http://failed.test/new"}})
		if novel.err != nil || !novel.keep {
			t.Fatal("unvisited independent URL suppressed", novel)
		}
		explicit := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: uri}, explicit: true})
		if explicit.err != nil || !explicit.keep {
			t.Fatal("explicit revisit suppressed", explicit)
		}
		better := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: uri}, persisted: true})
		if better.err != nil || !better.keep {
			t.Fatal("pending improvement suppressed", better)
		}
	}
	check(false)
	prepareColdFixture(t, s, path)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil {
		t.Fatal("cold receipt snapshot not restored")
	}
	check(true)
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal("exact replay failed", err)
	}
	counts, err = s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal("replay changed counters", counts, err)
	}
}

func TestMigrationPreservesFailedSchedulingHistoryWithoutVisitedAccounting(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	uri := "http://legacy-failed.test/page"
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "imported-known", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	for replay := 0; replay < 2; replay++ {
		if err = s.hydrateMigrationScheduling(ctx, []string{uri}, map[string]bool{uri: true}); err != nil {
			t.Fatal(err)
		}
	}
	view, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	q := &PagedQueue{}
	got := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: uri}})
	if got.err != nil || got.keep {
		t.Fatal("failed migration lost scheduling dedup", got)
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal("migration changed reporting semantics", counts, err)
	}
	if err = s.hydrateMigrationScheduling(ctx, []string{"http://unknown.test/page"}, map[string]bool{"http://unknown.test/page": true}); err == nil {
		t.Fatal("inconsistent capture silently accepted")
	}
}

func TestTerminalSeenCommitFailureDoesNotSplitDedupAndReportCounts(t *testing.T) {
	for _, afterSync := range []bool{false, true} {
		t.Run(fmt.Sprint(afterSync), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.Close() }()
			uri := "http://failed.test/page"
			input := NativeEffects{Identity: "failed-delivery", AccountURLs: true, Record: &report.SavedRecord{Key: "attempt", URI: uri, Host: "failed.test", Outcome: "failed"}}
			fault := errors.New("synthetic terminal commit failure")
			s.commitBatch = func(b *pebble.Batch) error {
				if afterSync {
					if e := b.Commit(pebble.Sync); e != nil {
						return e
					}
				}
				return fault
			}
			if _, err = s.CommitEffects(ctx, input); !errors.Is(err, fault) {
				t.Fatal(err)
			}
			s.Close()
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			counts, err := s.readURLCounts(ctx, "")
			want := uint64(0)
			if afterSync {
				want = 1
			}
			if err != nil || counts.Known != want || counts.Visited != 0 {
				t.Fatal("crash split counters and terminal receipt", counts, err)
			}
			if _, err = s.CommitEffects(ctx, input); err != nil {
				t.Fatal(err)
			}
			if _, err = s.CommitEffects(ctx, input); err != nil {
				t.Fatal(err)
			}
			counts, err = s.readURLCounts(ctx, "")
			if err != nil || counts.Known != 1 || counts.Visited != 0 {
				t.Fatal("recovery duplicated report counts", counts, err)
			}
			view, err := s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			defer view.reader.release()
			q := &PagedQueue{}
			got := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: uri}})
			if got.err != nil || got.keep {
				t.Fatal("recovery lost durable dedup", got)
			}
		})
	}
}
