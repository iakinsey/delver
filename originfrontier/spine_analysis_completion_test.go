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
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func completionFixture(t *testing.T, n int) message.AnalysisCompletion {
	t.Helper()
	m, _ := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("http://host-%d.test/page", n), RequestID: types.UUID(fmt.Sprintf("request-%d", n))}, StoreKey: "body"}, types.FetcherResponseType)
	c, e := message.NewAnalysisCompletion(m, strings.Repeat("a", 64))
	if e != nil {
		t.Fatal(e)
	}
	c.CompletedAt = time.Now().UnixNano()
	return c
}
func TestAnalysisCompletionRestartExpiryAndPurge(t *testing.T) {
	ctx := context.Background()
	_, p, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "owner")
	s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	c := completionFixture(t, 0)
	c.ExpiresAt = c.CompletedAt + int64(time.Hour)
	if found, e := s.AnalysisCompleted(ctx, c); e != nil || found {
		t.Fatal(found, e)
	}
	if e = s.CompleteAnalysis(ctx, c); e != nil {
		t.Fatal(e)
	}
	commits := s.syncCommits.Load()
	if e = s.CompleteAnalysis(ctx, c); e != nil || s.syncCommits.Load() != commits {
		t.Fatal("replay wrote again", e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenSpineStore(path, "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	if found, e := s.AnalysisCompleted(ctx, c); e != nil || !found {
		t.Fatal("lost committed proof", found, e)
	}
	// Only the target receipt is removed; neither cleanup nor expiry invents proof.
	other := completionFixture(t, 1)
	if e = s.CompleteAnalysis(ctx, other); e != nil {
		t.Fatal(e)
	}
	match := func(uri string) bool { return uri == c.URI }
	if e = s.CleanupCompactEvidence(ctx, match, false); e == nil {
		t.Fatal("proof omitted from purge verification")
	}
	if e = s.CleanupCompactEvidence(ctx, match, true); e != nil {
		t.Fatal(e)
	}
	if e = s.CleanupCompactEvidence(ctx, match, false); e != nil {
		t.Fatal(e)
	}
	if found, e := s.AnalysisCompleted(ctx, c); e != nil || found {
		t.Fatal("purged proof remains", found, e)
	}
	if found, e := s.AnalysisCompleted(ctx, other); e != nil || !found {
		t.Fatal("unrelated proof removed", found, e)
	}
	expired := completionFixture(t, 2)
	expired.CompletedAt = time.Now().Add(-2 * time.Hour).UnixNano()
	expired.ExpiresAt = time.Now().Add(-time.Hour).UnixNano()
	if e = s.CompleteAnalysis(ctx, expired); e != nil {
		t.Fatal(e)
	}
	if found, e := s.AnalysisCompleted(ctx, expired); e != nil || found {
		t.Fatal("expired proof authorizes completion", found, e)
	}
	// A new full successful processing can refresh an expired receipt.
	expired.CompletedAt = time.Now().UnixNano()
	expired.ExpiresAt = expired.CompletedAt + int64(time.Hour)
	if e = s.CompleteAnalysis(ctx, expired); e != nil {
		t.Fatal(e)
	}
	if found, e := s.AnalysisCompleted(ctx, expired); e != nil || !found {
		t.Fatal("proof not refreshed", found, e)
	}
	if _, _, e = s.retireAnalysisCompletions(ctx, nil, time.Now().Add(2*time.Hour)); e != nil {
		t.Fatal(e)
	}
	if found, e := s.AnalysisCompleted(ctx, expired); e != nil || found {
		t.Fatal("expired proof not removed", found, e)
	}
	if found, e := s.AnalysisCompleted(ctx, other); e != nil || !found {
		t.Fatal("permanent proof expired", found, e)
	}
	_, _ = p.Trigger(other.URI, "synthetic", "crawl", "run", 0)
	if _, e = s.AnalysisCompleted(ctx, other); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal("blocked replay accepted", e)
	}
	if e = s.CompleteAnalysis(ctx, other); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal("blocked receipt recreated", e)
	}
}
func TestAnalysisCompletionRejectsCorruptionAndFailedCommit(t *testing.T) {
	ctx := context.Background()
	_, p, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	c := completionFixture(t, 0)
	if e = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		return preparedURLSet(v, b, completionKey(c), []byte(`{"version":1}`))
	}}).err; e != nil {
		t.Fatal(e)
	}
	if _, e = s.AnalysisCompleted(ctx, c); e == nil {
		t.Fatal("malformed receipt trusted")
	}
	if e = s.CompleteAnalysis(ctx, c); e == nil {
		t.Fatal("malformed receipt overwritten")
	}
}
func TestAnalysisCompletionShardedMigrationAndReverseProjection(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, stores, layout, _ := ownerEventQueue(t, shards)
			c := completionFixture(t, shards)
			c.ExpiresAt = c.CompletedAt + int64(time.Hour)
			raw, _ := json.Marshal(c)
			record := frontier.ReplayDetectorRecord{Key: message.AnalysisCompletionPrefix + c.Key, Value: raw}
			for n := 0; n < 2; n++ {
				if e := q.ImportLegacyDetectorRecord(ctx, "receipt-migration", record); e != nil {
					t.Fatal(e)
				}
			}
			owner := layout.Owner("host-" + fmt.Sprint(shards) + ".test")
			if found, e := stores[owner].AnalysisCompleted(ctx, c); e != nil || !found {
				t.Fatal("migration routed proof incorrectly", found, e)
			}
			marker, closer, e := stores[owner].db.Get([]byte("format"))
			if e != nil {
				t.Fatal(e)
			}
			version, ok := spineFormatVersion(marker)
			closer.Close()
			if !ok || version != 30 {
				t.Fatal("completion format not fenced", version)
			}
		})
	}
}

func TestAnalysisCompletionSyncFailureDoesNotCreateProof(t *testing.T) {
	ctx := context.Background()
	_, p, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "owner")
	s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	c := completionFixture(t, 0)
	failure := errors.New("controlled completion sync failure")
	s.commitBatch = func(*pebble.Batch) error { return failure }
	if e = s.CompleteAnalysis(ctx, c); !errors.Is(e, failure) {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenSpineStore(path, "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	if found, e := s.AnalysisCompleted(ctx, c); e != nil || found {
		t.Fatal("failed commit published proof", found, e)
	}
	if e = s.CompleteAnalysis(ctx, c); e != nil {
		t.Fatal(e)
	}
}
func TestAnalysisCompletionMovementAndReverseProjection(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, e := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}, 1)
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	stores := []*SpineStore{q.backends[0].(*SpinePageBackend).Store}
	c := completionFixture(t, 0)
	c.ExpiresAt = c.CompletedAt + int64(time.Hour)
	if e := stores[0].CompleteAnalysis(ctx, c); e != nil {
		t.Fatal(e)
	}
	q.PauseDispatch(true)
	reader, e := q.OpenEvidenceRestoreSnapshot(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	var exported []frontier.ReplayDetectorRecord
	for {
		page, e := reader.NextPage(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		exported = append(exported, page.Rows...)
		if page.Done {
			break
		}
	}
	if e = reader.Close(); e != nil {
		t.Fatal(e)
	}
	if len(exported) != 1 || exported[0].Key != message.AnalysisCompletionPrefix+c.Key {
		t.Fatal("reverse projection lost proof", exported)
	}
	target, _, _, _ := ownerEventQueue(t, 2)
	if e = target.ImportLegacyDetectorRecord(ctx, "reverse-reimport", exported[0]); e != nil {
		t.Fatal(e)
	}
	if found, e := target.AnalysisCompleted(ctx, c); e != nil || !found {
		t.Fatal(found, e)
	}
	handoff, e := stores[0].Freeze(ctx)
	if e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(t.TempDir(), "moved")
	if e = stores[0].ExportFrozen(ctx, path, handoff); e != nil {
		t.Fatal(e)
	}
	moved, e := AdoptFrozenSpineStore(ctx, path, "replacement-owner", handoff, 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer moved.Close()
	if found, e := moved.AnalysisCompleted(ctx, c); e != nil || !found {
		t.Fatal("movement lost proof", found, e)
	}
	changed := completionFixture(t, 1)
	if e = stores[0].CompleteAnalysis(ctx, changed); !errors.Is(e, ErrFenced) {
		t.Fatal("stale owner wrote proof", e)
	}
}
func TestAnalysisCompletionMaintenanceIsBounded(t *testing.T) {
	ctx := context.Background()
	_, p, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for n := 0; n < 70; n++ {
		c := completionFixture(t, n)
		c.CompletedAt = 1
		c.ExpiresAt = 2
		if e = s.CompleteAnalysis(ctx, c); e != nil {
			t.Fatal(e)
		}
	}
	var after []byte
	total := 0
	for passes := 0; passes < 4; passes++ {
		next, scanned, e := s.retireAnalysisCompletions(ctx, after, time.Now())
		if e != nil || scanned > 32 {
			t.Fatal(scanned, e)
		}
		total += scanned
		after = next
		if len(after) == 0 {
			break
		}
	}
	if total != 70 {
		t.Fatal("expiry cursor skipped receipts", total)
	}
	if _, scanned, e := s.retireAnalysisCompletions(ctx, nil, time.Now()); e != nil || scanned != 0 {
		t.Fatal(scanned, e)
	}
}

func TestAnalysisCompletionConcurrentReplayCommitsOnce(t *testing.T) {
	ctx := context.Background()
	_, p, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	c := completionFixture(t, 0)
	before := s.syncCommits.Load()
	results := make(chan error, 32)
	for n := 0; n < 32; n++ {
		go func() { results <- s.CompleteAnalysis(ctx, c) }()
	}
	for n := 0; n < 32; n++ {
		if e = <-results; e != nil {
			t.Fatal(e)
		}
	}
	if got := s.syncCommits.Load() - before; got != 1 {
		t.Fatal("concurrent replay duplicated durable proof", got)
	}
}

func TestAnalysisCompletionExpiryDoesNotScanRetainedHistory(t *testing.T) {
	ctx := context.Background()
	_, p, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, p)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	for n := 0; n < 80; n++ {
		c := completionFixture(t, n)
		if n < 70 {
			c.ExpiresAt = c.CompletedAt + int64(time.Hour)
		}
		if n == 0 {
			c.CompletedAt = 1
			c.ExpiresAt = 2
		}
		if e = s.CompleteAnalysis(ctx, c); e != nil {
			t.Fatal(e)
		}
	}
	next, scanned, e := s.retireAnalysisCompletions(ctx, nil, time.Now())
	if e != nil || scanned != 1 || len(next) != 0 {
		t.Fatal("expiry scanned future/permanent history", scanned, string(next), e)
	}
	if _, scanned, e = s.retireAnalysisCompletions(ctx, nil, time.Now()); e != nil || scanned != 0 {
		t.Fatal(scanned, e)
	}
}
