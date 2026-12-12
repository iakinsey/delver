package originfrontier

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func TestReceiptAbsenceUsesExactHostCountsAndURLHashes(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "seed", AccountURLs: true, Edges: []report.URL{{URI: "http://a.test/one"}, {URI: "http://sub.b.test/two"}}, Visited: []string{"http://a.test/one"}}); err != nil {
		t.Fatal(err)
	}
	q := &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Policy: policy}}}
	backend := &SpinePageBackend{Store: s}
	for _, tc := range []struct {
		name  string
		entry protection.Entry
		want  bool
	}{
		{"absent-domain", protection.Entry{Value: "missing.test", Domain: true}, false},
		{"present-domain", protection.Entry{Value: "b.test", Domain: true}, true},
		{"present-url", protection.Entry{Value: "http://a.test/one"}, true},
		{"absent-url", protection.Entry{Value: "http://a.test/missing"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Install exactly the active source declaration; synthetic values only.
			cfg := policy.Configuration()
			cfg.Lists = append(cfg.Lists, protection.List{ID: tc.name, Name: tc.name, Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{tc.entry}})
			if err := policy.Update(cfg.Revision, cfg.Lists, cfg.Rules); err != nil {
				t.Fatal(err)
			}
			selector, err := newNativeAccountingSelector([]protection.Entry{tc.entry}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = q.prepareAccountingSelector(selector); err != nil {
				t.Fatal(err)
			}
			var inspected int64
			got, err := backend.receiptsMayMatch(ctx, selector, func(n int64) { inspected += n })
			if err != nil || got != tc.want {
				t.Fatal(got, err, "want", tc.want, "inspected", inspected)
			}
		})
	}
	// Incomplete accounting cannot be used as a negative proof.
	selector, _ := newNativeAccountingSelector([]protection.Entry{{Value: "missing.test", Domain: true}}, nil)
	if err = q.prepareAccountingSelector(selector); err != nil {
		t.Fatal(err)
	}
	if err = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error { return b.Delete(nativeURLHost("a.test"), nil) }}).err; err != nil {
		t.Fatal(err)
	}
	if _, err = backend.receiptsMayMatch(ctx, selector, nil); err == nil {
		t.Fatal("missing counter accepted as proof")
	}
}

func TestReceiptAbsenceDoesNotHoldOwnerOrAcceptStalePolicy(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for offset := 0; offset < 256; offset += 128 {
		input := NativeEffects{Identity: fmt.Sprint(offset), AccountURLs: true}
		for i := offset; i < offset+128; i++ {
			input.Edges = append(input.Edges, report.URL{URI: fmt.Sprintf("http://safe-%d.test/", i)})
		}
		if _, err = s.CommitEffects(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = policy.Trigger("http://missing.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	q := &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Policy: policy}}}
	selector, _ := newNativeAccountingSelector(nil, []protection.Target{{Site: "missing.test"}})
	if err = q.prepareAccountingSelector(selector); err != nil {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: s}
	seen := false
	_, err = backend.receiptsMayMatch(ctx, selector, func(n int64) {
		if seen {
			return
		}
		seen = true
		if _, e := s.CommitEffects(ctx, NativeEffects{Identity: "concurrent", AccountURLs: true, Edges: []report.URL{{URI: "http://unrelated.test/"}}}); e != nil {
			t.Fatal(e)
		}
		if _, e := policy.Trigger("http://another.test/", "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
			t.Fatal(e)
		}
	})
	if !seen || !errors.Is(err, protection.ErrChanged) {
		t.Fatal("stale proof accepted", seen, err)
	}
}

func TestReceiptAbsenceOpaqueLegacyURLAndUncoveredSelectors(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	uri := "http://legacy.test/private-path"
	row := report.URLReceipt{Key: sha256.Sum256([]byte(uri)), Host: "legacy.test", Visited: true}
	err = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		if err := s.prepareURLObservationsAt(v, b, []nativeURLObservation{{Legacy: &row}}, 0, nil); err != nil {
			return err
		}
		return b.Set([]byte("native-url/projected"), []byte{1}, nil)
	}}).err
	if err != nil {
		t.Fatal(err)
	}
	q := &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Policy: policy}}}
	backend := &SpinePageBackend{Store: s}
	state := policy.Configuration()
	entry := protection.Entry{Value: uri}
	list := protection.List{ID: "url", Name: "URL", Refresh: "6h", Updated: time.Now(), Enabled: true, Entries: []protection.Entry{entry}}
	if err = policy.Update(state.Revision, []protection.List{list}, state.Rules); err != nil {
		t.Fatal(err)
	}
	selector, _ := newNativeAccountingSelector([]protection.Entry{entry}, nil)
	if err = q.prepareAccountingSelector(selector); err != nil {
		t.Fatal(err)
	}
	if maybe, err := backend.receiptsMayMatch(ctx, selector, nil); !maybe || err != nil {
		t.Fatal("opaque URL not found", maybe, err)
	}
	uncovered, _ := newNativeAccountingSelector(nil, []protection.Target{{Site: "unblocked.test"}})
	if err = q.prepareAccountingSelector(uncovered); err != nil {
		t.Fatal(err)
	}
	if maybe, err := backend.receiptsMayMatch(ctx, uncovered, nil); !maybe || err != nil {
		t.Fatal("uncovered selector supplied proof", maybe, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := backend.receiptsMayMatch(canceled, selector, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestReceiptAbsenceWaitsPreviouslyAdmittedWrites(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "safe", AccountURLs: true, Edges: []report.URL{{URI: "http://safe.test/"}}}); err != nil {
		t.Fatal(err)
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- policy.GuardMany([]string{"http://gone.test/"}, func() error { close(entered); <-release; return nil })
	}()
	<-entered
	if _, err = policy.Trigger("http://gone.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		close(release)
		t.Fatal(err)
	}
	q := &PagedQueue{ReadyQueue: &ReadyQueue{options: ReadyQueueOptions{Policy: policy}}}
	selector, _ := newNativeAccountingSelector(nil, []protection.Target{{Site: "gone.test"}})
	if err = q.prepareAccountingSelector(selector); err != nil {
		close(release)
		t.Fatal(err)
	}
	proof := make(chan error, 1)
	go func() {
		possible, err := (&SpinePageBackend{Store: s}).receiptsMayMatch(ctx, selector, nil)
		if err == nil && possible {
			err = errors.New("unexpected positive proof")
		}
		proof <- err
	}()
	select {
	case err := <-proof:
		close(release)
		<-finished
		t.Fatal("proof passed an admitted write", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	<-finished
	select {
	case err := <-proof:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proof did not resume")
	}
}

func TestReceiptAbsenceIntegratedPurgeReplayAndVerification(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, projected := range []bool{false, true} {
			t.Run(fmt.Sprintf("shards=%d/projected=%t", shards, projected), func(t *testing.T) {
				ctx := context.Background()
				policy, root := pageQueueFixture(t)
				q, err := OpenSpineQueue(ctx, filepath.Join(root, "spine"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, NativeURLAccounting: true}, shards)
				if err != nil {
					t.Fatal(err)
				}
				defer q.Close()
				receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
				if err != nil {
					t.Fatal(err)
				}
				defer receiver.Close()
				receiver.SetProtection(policy)
				if err = q.BindReportProjection(receiver); err != nil {
					t.Fatal(err)
				}
				sources, err := q.NativeReportSources()
				if err != nil {
					t.Fatal(err)
				}
				for i, uri := range []string{"http://gone.test/", "http://safe.test/"} {
					owner := q.ownerIndex(site.Key(uri))
					if _, err = sources[owner].Store.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprint(i), AccountURLs: true, Visited: []string{uri}, Record: &report.SavedRecord{URI: uri, Key: fmt.Sprint(i), Timestamp: int64(i + 1), Status: 200, Outcome: "success"}}); err != nil {
						t.Fatal(err)
					}
				}
				if projected {
					drainNativeProjection(t, ctx, q)
				}
				if _, err = policy.Trigger("http://gone.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
				targets := []protection.Target{{Site: "gone.test"}}
				if err = q.PurgeProtection(ctx, nil, targets); err != nil {
					t.Fatal(err)
				}
				if q.cleanupReceiptSkips.Load() < int64(shards-1) {
					t.Fatal("unrelated shards were fully scanned")
				}
				if !projected && q.cleanupRecords[cleanupReceipts].Load() != 0 {
					t.Fatal("hot removal still scanned historical receipts")
				}
				before := q.cleanupReceiptSkips.Load()
				if err = q.VerifyProtection(ctx, nil, targets); err != nil {
					t.Fatal(err)
				}
				if q.cleanupReceiptSkips.Load() != before+int64(shards) {
					t.Fatal("verification did not use exact absence")
				}
				if err = q.PurgeProtection(ctx, nil, targets); err != nil {
					t.Fatal(err)
				}
				drainNativeProjection(t, ctx, q)
				counts, err := receiver.Counts(ctx)
				if err != nil || counts.Known != 1 || counts.Visited != 1 {
					t.Fatal("unrelated accounting changed", counts, err)
				}
			})
		}
	}
}
