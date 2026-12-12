package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"path/filepath"
	"testing"
)

func TestNativeEffectsOneDurableBoundaryAndReplayAfterCompletion(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	input := NativeEffects{Identity: "delivery-chunk", Work: []Work{{URL: "http://b.test/page", Origin: "http://b.test", Site: "b.test", Source: "http://a.test/"}}, Edges: []report.URL{{URI: "http://b.test/page", Origin: "http://a.test/"}}, Visited: []string{"http://a.test/"}}
	commits := 0
	s.commitBatch = func(b *pebble.Batch) error { commits++; return b.Commit(pebble.Sync) }
	effect, err := s.CommitEffects(context.Background(), input)
	if err != nil || commits != 1 || len(effect.Pages) != 1 {
		t.Fatal(effect, commits, err)
	}
	events, err := s.ReportEffects(context.Background(), 0, 128)
	if err != nil || len(events) != 1 || len(events[0].Edges) != 1 {
		t.Fatal(events, err)
	}
	// Projection events must not duplicate discovery payloads or page bodies.
	raw, _ := json.Marshal(events[0])
	var fields map[string]json.RawMessage
	json.Unmarshal(raw, &fields)
	if _, ok := fields["Work"]; ok {
		t.Fatal("discovery payload copied into projection")
	}
	if err = s.Complete(context.Background(), effect.Pages[0], []int{0}); err != nil {
		t.Fatal(err)
	}
	beforeReplay := commits
	if _, err = s.CommitEffects(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if commits != beforeReplay {
		t.Fatal("committed replay issued another sync", beforeReplay, commits)
	}
	if p, done, _, _ := s.Counts(); p != 0 || done != 1 {
		t.Fatal("completed delivery replay resurrected work", p, done)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	input.Edges[0].Origin = "http://other.test/"
	if _, err = s.CommitEffects(context.Background(), input); err == nil {
		t.Fatal("changed replay accepted")
	}
}
func TestNativeEffectsFailureAndProtectionPublishNeitherSide(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	input := NativeEffects{Identity: "source", Work: []Work{{URL: "http://b.test/", Origin: "http://b.test", Site: "b.test"}}, Edges: []report.URL{{URI: "http://b.test/", Origin: "http://blocked.test/"}}}
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(context.Background(), input); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("source edge bypassed protection", err)
	}
	input.Edges[0].Origin = "http://a.test/"
	failure := errors.New("controlled WAL failure")
	s.commitBatch = func(*pebble.Batch) error { return failure }
	if _, err = s.CommitEffects(context.Background(), input); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if p, _, _, _ := s.Counts(); p != 0 {
		t.Fatal("failed discoveries published", p)
	}
	events, err := s.ReportEffects(context.Background(), 0, 128)
	if err != nil || len(events) != 0 {
		t.Fatal("failed report event published", events, err)
	}
}

func TestNativeSavedRecordCanonicalIdentityCannotSilentlyDisappear(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	record := &report.SavedRecord{Key: "delivery-record", URI: "http://site.test/a", Outcome: "failed"}
	if _, e = s.CommitEffects(ctx, NativeEffects{Identity: "record", Record: record}); e != nil {
		t.Fatal(e)
	}
	if record.Host != "" {
		t.Fatal("record preparation mutated caller-owned metadata")
	}
	rows, e := s.ReportEffects(ctx, 0, 128)
	if e != nil || len(rows) != 1 || rows[0].Record.Host != "site.test" {
		t.Fatal(rows, e)
	}
	before := s.syncCommits.Load()
	if _, e = s.CommitEffects(ctx, NativeEffects{Identity: "missing-key", Record: &report.SavedRecord{URI: record.URI}}); e == nil {
		t.Fatal("record without an idempotency key was accepted")
	}
	if _, e = s.CommitEffects(ctx, NativeEffects{Identity: "wrong-host", Record: &report.SavedRecord{Key: "wrong", URI: record.URI, Host: "unrelated.test"}}); e == nil {
		t.Fatal("mismatched host was accepted")
	}
	if s.syncCommits.Load() != before {
		t.Fatal("rejected record changed durable source state")
	}
}
