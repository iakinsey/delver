package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// Test preparation runs under the shard's ownership. It never starts a worker
// or opens a destination, and retains metadata only.
func prepareColdFixture(t *testing.T, s *SpineStore, path string) {
	t.Helper()
	root := coldSnapshotRoot(path)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "owner"), []byte(s.token), 0600); err != nil {
		t.Fatal(err)
	}
	counts, err := s.readURLCounts(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(root, "receipts.bin"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := newColdDirectoryWriter(newColdDirectoryScreen(f, counts.Known))
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	revision := view.coldRevision
	it, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
	if err != nil {
		t.Fatal(err)
	}
	for it.First(); it.Valid(); it.Next() {
		var row nativeURLReceipt
		if err = json.Unmarshal(it.Value(), &row); err != nil {
			t.Fatal(err)
		}
		if err = w.addReceipt(it.Key()[1:], row); err != nil {
			t.Fatal(err)
		}
	}
	err = it.Error()
	it.Close()
	view.reader.release()
	if err != nil {
		t.Fatal(err)
	}
	if err = w.finish(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	meta := coldSnapshotMeta{Version: 1, Owner: s.token, Policy: s.policy.DestinationDigest(), Records: counts.Known, DataSHA256: hex.EncodeToString(sum[:]), Epoch: s.coldEpoch, Revision: revision, Complete: true}
	raw, _ = json.Marshal(meta)
	if err = os.WriteFile(filepath.Join(root, "meta.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.sealColdSnapshot(context.Background(), meta); err != nil {
		t.Fatal(err)
	}
}

func TestColdSnapshotInvalidationAndRestartPreserveAccounting(t *testing.T) {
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
	ctx := context.Background()
	uri := "http://fixture.test/a"
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "known", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil {
		t.Fatal("sealed cold snapshot did not load")
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "known-again", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	if s.cold.hits.Load() == 0 {
		t.Fatal("accounting did not use cold receipt")
	}
	phaseMetrics := map[string]int64{}
	s.cold.readTiming.addMetrics(phaseMetrics, "native_cold_read_")
	s.cold.policyTiming.addMetrics(phaseMetrics, "native_cold_policy_")
	for _, prefix := range []string{"native_cold_read_", "native_cold_policy_"} {
		if phaseMetrics[prefix+"count"] == 0 || phaseMetrics[prefix+"total_ns"] < phaseMetrics[prefix+"max_ns"] {
			t.Fatal("cold lookup phase missing from bounded diagnostics", prefix, phaseMetrics)
		}
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "visit", AccountURLs: true, Visited: []string{uri}}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "visit-again", AccountURLs: true, Visited: []string{uri}}); err != nil {
		t.Fatal(err)
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 1 || counts.Next != 1 {
		t.Fatal("cache changed accounting", counts, err)
	}
	if s.cold.dirtyReads.Load() == 0 {
		t.Fatal("changed receipt was served from the immutable base")
	}
	if _, closer, err := s.db.Get(coldSnapshotSealKey); err == nil {
		closer.Close()
		t.Fatal("changed database retained reusable cold seal")
	} else if !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil {
		t.Fatal("bounded dirty checkpoint did not preserve the reusable base")
	}
	if _, _, usable := s.cold.receipt(nativeURLKey(uri), "fixture.test", uri); usable {
		t.Fatal("stale receipt was served after restart")
	}
	counts, err = s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal("restart lost accounting", counts, err)
	}
}

func TestColdSnapshotSealRejectsChangedSourceAndOwnerEpoch(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	view, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	meta := coldSnapshotMeta{Version: 1, Owner: s.token, Policy: policy.DestinationDigest(), Epoch: s.coldEpoch, Revision: view.coldRevision}
	view.reader.release()
	if _, err = s.CommitEffects(context.Background(), NativeEffects{Identity: "new-source", AccountURLs: true, Edges: []report.URL{{URI: "http://fixture.test/a"}}}); err != nil {
		t.Fatal(err)
	}
	if err = s.sealColdSnapshot(context.Background(), meta); err == nil || !strings.Contains(err.Error(), "source changed") {
		t.Fatal("changed source was sealed", err)
	}
	meta.Epoch = "previous-owner-process"
	if err = s.sealColdSnapshot(context.Background(), meta); err == nil || !strings.Contains(err.Error(), "source changed") {
		t.Fatal("previous process snapshot was sealed", err)
	}
}

func TestColdSnapshotInactiveCopyRemovedBeforeNoMatchCleanup(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "original", AccountURLs: true, Edges: []report.URL{{URI: "http://fixture.test/a"}}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	s.Close()
	if _, err = policy.Trigger("http://unrelated.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cold != nil {
		t.Fatal("changed policy accepted an old cache")
	}
	ledger, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err = s.bindURLAccountingProjection(ledger, "fixture"); err != nil {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: s}
	var cursor uint64
	for {
		next, _, done, err := backend.CleanupURLAccounting(ctx, cursor, func(string) bool { return false }, true)
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
		if done {
			break
		}
	}
	if _, err = os.Lstat(coldSnapshotRoot(path)); !os.IsNotExist(err) {
		t.Fatal("inactive derived copy escaped cleanup", err)
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 {
		t.Fatal("unrelated primary state changed", counts, err)
	}
}

func TestColdSnapshotConcurrentHistoryPreservesPinnedViews(t *testing.T) {
	for _, purge := range []bool{false, true} {
		t.Run(fmt.Sprint("purge=", purge), func(t *testing.T) {
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			uri := "http://fixture.test/a"
			victim := ""
			effect := NativeEffects{Identity: "initial", AccountURLs: true, Edges: []report.URL{{URI: uri}}}
			if purge {
				geometry := newColdDirectoryScreen(nil, 2)
				for i := 0; ; i++ {
					victim = fmt.Sprint("http://blocked.test/", i)
					if geometry.bucket(nativeURLKey(victim)[1:]) == geometry.bucket(nativeURLKey(uri)[1:]) {
						break
					}
				}
				effect.Edges = append(effect.Edges, report.URL{URI: victim})
				effect.Visited = []string{uri, victim}
			}
			if _, err = s.CommitEffects(ctx, effect); err != nil {
				t.Fatal(err)
			}
			prepareColdFixture(t, s, path)
			s.Close()
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			old, err := s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			defer old.reader.release()
			q := &PagedQueue{}
			put := readyCommand{work: Work{URL: uri}}
			stop := make(chan struct{})
			failures := make(chan nativeHistoryLookup, 4)
			var readers sync.WaitGroup
			for range 4 {
				readers.Add(1)
				go func() {
					defer readers.Done()
					scratch, slot := nativeHistoryScratch(old)
					defer releaseNativeHistoryScratch(slot)
					for {
						select {
						case <-stop:
							return
						default:
						}
						got := q.lookupNativeHistoryScratch(ctx, old, put, scratch)
						if got.err != nil || got.keep != !purge || (got.visited == uri) != purge {
							failures <- got
							return
						}
					}
				}()
			}
			if purge {
				if _, e := policy.Trigger(victim, "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
					close(stop)
					readers.Wait()
					t.Fatal(e)
				}
				ledger, e := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
				if e == nil {
					e = s.bindURLAccountingProjection(ledger, "fixture")
				}
				if e == nil {
					var cursor uint64
					for {
						next, _, done, failure := (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, cursor, func(candidate string) bool { return candidate == victim }, true)
						e = failure
						cursor = next
						if e != nil || done {
							break
						}
					}
				}
				if ledger != nil {
					ledger.Close()
				}
				err = e
			} else {
				_, err = s.CommitEffects(ctx, NativeEffects{Identity: "visit", AccountURLs: true, Visited: []string{uri}})
			}
			close(stop)
			readers.Wait()
			close(failures)
			if err != nil {
				t.Fatal(err)
			}
			for failure := range failures {
				t.Fatal("history crossed its pinned state", failure)
			}
			latest, err := s.acquireSpineView(true)
			if err != nil {
				t.Fatal(err)
			}
			defer latest.reader.release()
			got := q.lookupNativeHistory(ctx, latest, put)
			if got.err != nil || got.keep || got.visited != uri {
				t.Fatal("latest view retained stale history", got)
			}
			if purge {
				got = q.lookupNativeHistory(ctx, latest, readyCommand{work: Work{URL: victim}})
				if got.err != nil || !got.keep || got.visited != "" {
					t.Fatal("deleted receipt remained visible", got)
				}
			}
		})
	}
}

func TestColdSnapshotReaderBuffersNeverWaitAndClearOnRelease(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uri := "http://fixture.test/a"
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "initial", AccountURLs: true, Edges: []report.URL{{URI: uri}}, Visited: []string{uri}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	view, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	var slots []*coldReadBuffer
	for range nativeHistoryReaderCount {
		buf, slot := nativeHistoryScratch(view)
		if slot == nil || len(buf) != nativeHistoryScratchBytes {
			t.Fatal("missing bounded reader buffer")
		}
		buf[0] = 0xa5
		slots = append(slots, slot)
	}
	buf, slot := nativeHistoryScratch(view)
	if slot != nil || buf != nil {
		t.Fatal("busy buffer was shared")
	}
	q := &PagedQueue{}
	got := q.lookupNativeHistory(ctx, view, readyCommand{work: Work{URL: uri}})
	if got.err != nil || got.keep || got.visited != uri {
		t.Fatal("exhausted scratch did not use primary", got)
	}
	for _, slot := range slots {
		releaseNativeHistoryScratch(slot)
	}
	for _, slot := range slots {
		for _, value := range slot.data {
			if value != 0 {
				t.Fatal("released scratch retained metadata")
			}
		}
	}
}

func TestColdSnapshotOwnedPreparationFiltersPolicyAndLoadsRuntime(t *testing.T) {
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
	ctx := context.Background()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "source", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/a"}, {URI: "http://allowed.test/a"}}, Visited: []string{"http://blocked.test/a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://blocked.test/a", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	rows, excluded, err := prepareCapturedColdSnapshot(s, path, func(string) bool { return true })
	if err != nil || rows != 1 || excluded != 1 {
		t.Fatal("protected preparation", rows, excluded, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil {
		t.Fatal("prepared snapshot did not load")
	}
	if s.cold.meta.Complete {
		t.Fatal("filtered snapshot claimed complete coverage")
	}
	got := (&PagedQueue{}).lookupNativeHistory(ctx, s.view.Load(), readyCommand{work: Work{URL: "http://blocked.test/a"}})
	if got.err != nil || got.keep || got.visited != "http://blocked.test/a" {
		t.Fatal("partial cache changed exact historical lookup", got)
	}
	var scratch [64 << 10]byte
	present, _, err := s.cold.reader.lookup(nativeURLKey("http://blocked.test/a")[1:], scratch[:])
	if err != nil || present {
		t.Fatal("blocked receipt persisted", present, err)
	}
	present, _, err = s.cold.reader.lookup(nativeURLKey("http://allowed.test/a")[1:], scratch[:])
	if err != nil || !present {
		t.Fatal("eligible receipt omitted", present, err)
	}
}

func TestColdSnapshotExplicitCoverageUpgradePreservesState(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "known", AccountURLs: true, Edges: []report.URL{{URI: "http://fixture.test/a"}}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	var meta coldSnapshotMeta
	raw, err := os.ReadFile(filepath.Join(coldSnapshotRoot(path), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	meta.Complete = false
	raw, _ = json.Marshal(meta)
	if err = os.WriteFile(filepath.Join(coldSnapshotRoot(path), "meta.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.sealColdSnapshot(ctx, meta); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil || s.cold.meta.Complete {
		t.Fatal("old artifact did not retain conservative coverage")
	}
	if err = certifyCapturedColdCoverage(s); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cold == nil || !s.cold.meta.Complete {
		t.Fatal("explicit coverage upgrade did not persist")
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 {
		t.Fatal("coverage upgrade changed URL state", counts, err)
	}
}

func TestColdSnapshotMovementRemovesDerivedCopyAndPreservesReceipts(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "source")
	s, err := OpenSpineStore(path, "old-owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	ctx := context.Background()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "source", AccountURLs: true, Edges: []report.URL{{URI: "http://fixture.test/a"}}, Visited: []string{"http://fixture.test/a"}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil
	s, err = OpenSpineStore(path, "old-owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if s.cold == nil {
		t.Fatal("missing source cache")
	}
	handoff, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(coldSnapshotRoot(path)); !os.IsNotExist(err) {
		t.Fatal("movement retained derived copy", err)
	}
	export := filepath.Join(t.TempDir(), "export")
	if err = s.ExportFrozen(ctx, export, handoff); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, export, "new-owner", handoff, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	if moved.cold != nil {
		t.Fatal("moved shard reused previous owner's derived cache")
	}
	counts, err := moved.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal("movement lost accounting", counts, err)
	}
}

func TestColdSnapshotPolicyChangePurgesRecordsWithoutBlockingUnrelatedWork(t *testing.T) {
	exerciseColdCleanup(t, false)
}
func TestColdSnapshotCorruptCopyDoesNotStallCleanup(t *testing.T) { exerciseColdCleanup(t, true) }

func exerciseColdCleanup(t *testing.T, corrupt bool) {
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
	ctx := context.Background()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "first", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/"}, {URI: "http://unchanged.test/"}}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	s.Close()
	s = nil
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "unrelated", AccountURLs: true, Edges: []report.URL{{URI: "http://allowed.test/"}}}); err != nil {
		t.Fatal("cleanup blocked unrelated metadata", err)
	}
	if !s.cold.positiveOnly.Load() {
		t.Fatal("changed policy trusted snapshot misses")
	}
	ledger, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err = s.bindURLAccountingProjection(ledger, "cold-fixture"); err != nil {
		t.Fatal(err)
	}
	if corrupt {
		var bad [1]byte
		bad[0] = 0xff
		if _, err = s.cold.reader.file.WriteAt(bad[:], int64(s.cold.reader.bucket(nativeURLKey("http://blocked.test/")[1:]))*coldRawDirectoryEntry+20); err != nil {
			t.Fatal(err)
		}
	}
	backend := &SpinePageBackend{Store: s}
	var cursor uint64
	for {
		next, _, done, err := backend.CleanupURLAccounting(ctx, cursor, func(uri string) bool { return strings.Contains(uri, "blocked.test") }, true)
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
		if done {
			break
		}
	}
	if corrupt {
		if _, err = os.Lstat(coldSnapshotRoot(path)); !os.IsNotExist(err) {
			t.Fatal("corrupt derived copy remains", err)
		}
		if !s.cold.disabled.Load() || s.cold.failures.Load() == 0 {
			t.Fatal("failed optional cache remained active")
		}
		counts, err := s.readURLCounts(ctx, "")
		if err != nil || counts.Known != 2 {
			t.Fatal("corrupt cache stalled authoritative cleanup", counts, err)
		}
		return
	}
	raw, err := os.ReadFile(filepath.Join(coldSnapshotRoot(path), "receipts.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, nativeURLKey("http://blocked.test/")[1:]) {
		t.Fatal("purged URL remained in cold snapshot")
	}
	if s.cold.disabled.Load() {
		t.Fatal("targeted purge disabled unrelated cache reads")
	}
	before := s.cold.hits.Load()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "unchanged", AccountURLs: true, Edges: []report.URL{{URI: "http://unchanged.test/"}}}); err != nil {
		t.Fatal(err)
	}
	if s.cold.hits.Load() <= before {
		t.Fatal("unrelated cached receipt was lost")
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "blocked", AccountURLs: true, Edges: []report.URL{{URI: "http://blocked.test/"}}}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("protection bypass", err)
	}
}

func TestColdSnapshotCorruptionFallsBackToAuthoritativeReceipt(t *testing.T) {
	exerciseColdReadCorruption(t, false)
}

func TestColdSnapshotStartupDefersBucketValidationUntilAccess(t *testing.T) {
	exerciseColdReadCorruption(t, true)
}

func TestColdSnapshotErasureBeforeFailedPrimaryCommitRejectsRestart(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	uri := "http://fixture.test/a"
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "original", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	s.commitBatch = func(*pebble.Batch) error { return errors.New("synthetic before sync") }
	err = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error { return preparedURLSet(v, b, nativeURLKey(uri), nil) }}).err
	if err == nil {
		t.Fatal("expected primary failure")
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.cold != nil {
		t.Fatal("partially erased snapshot reused old primary seal")
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "replay", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 {
		t.Fatal("partial erasure changed durable state", counts, err)
	}
}

func exerciseColdReadCorruption(t *testing.T, beforeOpen bool) {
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
	ctx := context.Background()
	uri := "http://fixture.test/"
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "first", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal(err)
	}
	prepareColdFixture(t, s, path)
	s.Close()
	s = nil
	if !beforeOpen {
		s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(filepath.Join(coldSnapshotRoot(path), "receipts.bin"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte{0xff}, newColdDirectoryScreen(f, 1).data+33); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if beforeOpen {
		s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if err != nil {
			t.Fatal(err)
		}
		if s.cold == nil {
			t.Fatal("startup scanned body instead of validating buckets on access")
		}
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "again", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
		t.Fatal("bad cache failed crawl", err)
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Next != 1 {
		t.Fatal("corruption changed counts", counts, err)
	}
	if s.cold.failures.Load() == 0 {
		t.Fatal("corruption was not observed")
	}
}

func TestColdSnapshotCommitFailureKeepsSealConsistentWithDurableState(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprint(durable), func(t *testing.T) {
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "spine")
			ctx := context.Background()
			uri := "http://fixture.test/"
			s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if s != nil {
					s.Close()
				}
			}()
			if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "known", AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
				t.Fatal(err)
			}
			prepareColdFixture(t, s, path)
			s.Close()
			s = nil
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			failure := errors.New("synthetic commit boundary")
			s.commitBatch = func(b *pebble.Batch) error {
				if durable {
					if err := b.Commit(pebble.Sync); err != nil {
						return err
					}
				}
				return failure
			}
			if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "visited", AccountURLs: true, Visited: []string{uri}}); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			s.Close()
			s = nil
			s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
			if err != nil {
				t.Fatal(err)
			}
			counts, err := s.readURLCounts(ctx, "")
			want := uint64(0)
			if durable {
				want = 1
			}
			if err != nil || counts.Known != 1 || counts.Visited != want {
				t.Fatal("commit boundary lost state", counts, err)
			}
			if (s.cold != nil) == durable {
				t.Fatal("seal did not follow the same durable boundary", durable)
			}
		})
	}
}
