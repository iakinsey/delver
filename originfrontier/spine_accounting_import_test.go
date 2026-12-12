package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/iakinsey/delver/report"
)

func TestLegacyURLReceiptImportCursorActivationAndHydration(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	reportPath := filepath.Join(root, "report.sqlite")
	receiver, err := report.Open(reportPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	urls := make([]report.URL, 260)
	for i := range urls {
		urls[i] = report.URL{URI: fmt.Sprintf("http://site.test/%d", i)}
	}
	if err = receiver.Discover(ctx, urls); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if err = receiver.Response(ctx, urls[i].URI, 200); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := receiver.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	path := filepath.Join(root, "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	digest := sha256.New()
	var all []report.URLReceipt
	var first []report.URLReceipt
	importer, err := s.newURLReceiptImporter("source-snapshot", policy.DestinationDigest())
	if err != nil {
		t.Fatal(err)
	}
	for {
		rows, done, e := snapshot.Next(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		if len(rows) > 0 {
			if first == nil {
				first = append(first, rows...)
			}
			if e = importer.Import(ctx, rows); e != nil {
				t.Fatal(e)
			}
			for _, row := range rows {
				report.HashURLReceipt(digest, row)
			}
			all = append(all, rows...)
		}
		if done {
			break
		}
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 260 || counts.Visited != 10 {
		t.Fatal(counts, err)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	importer, err = s.newURLReceiptImporter("source-snapshot", policy.DestinationDigest())
	if err != nil {
		t.Fatal(err)
	}
	before := s.syncCommits.Load()
	if err = importer.Import(ctx, first); err != nil {
		t.Fatal(err)
	}
	if s.syncCommits.Load() != before {
		t.Fatal("import replay introduced a commit")
	}
	if err = importer.Import(ctx, []report.URLReceipt{all[128], all[127]}); err == nil {
		t.Fatal("unsorted import accepted")
	}
	snapshot.Close()
	var expected [32]byte
	copy(expected[:], digest.Sum(nil))
	if err = receiver.ActivateNativeURLAccounting(ctx, expected, 260, 10); err != nil {
		t.Fatal(err)
	}
	if _, err = receiver.OpenURLReceiptSnapshot(ctx); err == nil {
		t.Fatal("inactive SQL receipts exported as authoritative")
	}
	// A known legacy URI hydrates its location without increasing known counts.
	if _, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "after-cutover", Visited: []string{urls[20].URI}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	after, err := receiver.Counts(ctx)
	if err != nil || after.Known != 260 || after.Visited != 11 {
		t.Fatal(after, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 260 || native.Visited != 11 {
		t.Fatal(native, err)
	}
}
func TestLegacyURLReceiptImportRejectsBlockedHashesAndPolicyChanges(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	importer, err := s.newURLReceiptImporter("snapshot", policy.DestinationDigest())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = policy.Trigger("http://blocked.test/a", "synthetic", "crawl", "run", 0)
	row := report.URLReceipt{Key: sha256.Sum256([]byte("http://allowed.test/a")), Host: "allowed.test"}
	if err = importer.Import(ctx, []report.URLReceipt{row}); err == nil {
		t.Fatal("changed policy did not invalidate import")
	}
	importer, err = s.newURLReceiptImporter("snapshot2", policy.DestinationDigest())
	if err != nil {
		t.Fatal(err)
	}
	row.Host = "blocked.test"
	row.Key = sha256.Sum256([]byte("http://blocked.test/a"))
	if err = importer.Import(ctx, []report.URLReceipt{row}); err == nil {
		t.Fatal("blocked legacy receipt imported")
	}
	counts, err := s.readURLCounts(ctx, "")
	if err != nil || counts.Known != 0 {
		t.Fatal(counts, err)
	}
}

func TestLegacyURLReceiptReverseProjectionPreservesNewWorkAndReplay(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = receiver.Discover(ctx, []report.URL{{URI: "http://site.test/old"}}); err != nil {
		t.Fatal(err)
	}
	source, err := receiver.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := source.Next(ctx, 128)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for _, r := range rows {
		report.HashURLReceipt(h, r)
	}
	var original [32]byte
	copy(original[:], h.Sum(nil))
	source.Close()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	importer, err := s.newURLReceiptImporter("source", policy.DestinationDigest())
	if err != nil {
		t.Fatal(err)
	}
	if err = importer.Import(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if err = receiver.ActivateNativeURLAccounting(ctx, original, 1, 0); err != nil {
		t.Fatal(err)
	}
	_, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "new-work", Edges: []report.URL{{URI: "http://site.test/new"}}, Visited: []string{"http://site.test/old", "http://site.test/new"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	native, err := s.openURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	all, done, err := native.Next(ctx, 128)
	if err != nil || !done || len(all) != 2 {
		t.Fatal(all, done, err)
	}
	h = sha256.New()
	for _, r := range all {
		report.HashURLReceipt(h, r)
	}
	var expected [32]byte
	copy(expected[:], h.Sum(nil))
	if err = receiver.BeginLegacyURLReceiptRestore(ctx, "rollback-one"); err != nil {
		t.Fatal(err)
	}
	if err = receiver.AppendLegacyURLReceiptRestore(ctx, "rollback-one", all); err != nil {
		t.Fatal(err)
	}
	if err = receiver.AppendLegacyURLReceiptRestore(ctx, "rollback-one", all); err != nil {
		t.Fatal("restore replay", err)
	}
	wrong := expected
	wrong[0] ^= 1
	if err = receiver.FinishLegacyURLReceiptRestore(ctx, "rollback-one", wrong, 2, 2); err == nil {
		t.Fatal("incorrect digest accepted")
	}
	if err = receiver.FinishLegacyURLReceiptRestore(ctx, "rollback-one", expected, 2, 2); err != nil {
		t.Fatal(err)
	}
	// Work completed after rollback cannot be overwritten by completion replay.
	if err = receiver.Discover(ctx, []report.URL{{URI: "http://site.test/after-rollback"}}); err != nil {
		t.Fatal(err)
	}
	if err = receiver.FinishLegacyURLReceiptRestore(ctx, "rollback-one", expected, 2, 2); err != nil {
		t.Fatal(err)
	}
	count, err := receiver.Counts(ctx)
	if err != nil || count.Known != 3 || count.Visited != 2 {
		t.Fatal(count, err)
	}
	restored, err := receiver.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	restoredRows, done, err := restored.Next(ctx, 128)
	if err != nil || !done || len(restoredRows) != 3 {
		t.Fatal(restoredRows, done, err)
	}
}

func TestLegacyOpaqueURLProtectionUsesExactHashAndKeepsSibling(t *testing.T) {
	for _, sequential := range []bool{false, true} {
		t.Run(fmt.Sprintf("sequential=%t", sequential), func(t *testing.T) {
			testLegacyOpaqueURLProtection(t, sequential)
		})
	}
}

func testLegacyOpaqueURLProtection(t *testing.T, sequential bool) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	blocked := "http://site.test/blocked"
	allowed := "http://site.test/allowed"
	if err = receiver.Discover(ctx, []report.URL{{URI: blocked}, {URI: allowed}}); err != nil {
		t.Fatal(err)
	}
	source, err := receiver.OpenURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := source.Next(ctx, 128)
	if err != nil {
		t.Fatal(err)
	}
	source.Close()
	h := sha256.New()
	for _, row := range rows {
		report.HashURLReceipt(h, row)
	}
	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	importer, err := s.newURLReceiptImporter("snapshot", policy.DestinationDigest())
	if err != nil {
		t.Fatal(err)
	}
	if err = importer.Import(ctx, rows); err != nil {
		t.Fatal(err)
	}
	if err = receiver.ActivateNativeURLAccounting(ctx, digest, 2, 0); err != nil {
		t.Fatal(err)
	}
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "after-cutover", Visited: []string{allowed}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	state := policy.Configuration()
	entries := []protection.Entry{{Value: blocked}}
	list := protection.List{ID: "specific-url", Name: "Specific URL", Enabled: true, Refresh: "6h", Updated: time.Now().UTC(), Entries: entries}
	if err = policy.Update(state.Revision, []protection.List{list}, state.Rules); err != nil {
		t.Fatal(err)
	}
	scope, selector, err := withNativeAccountingTargets(ctx, entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: s}
	cleanup := func(remove bool) error {
		if sequential {
			_, _, _, err := backend.cleanupURLAccountingByKey(scope, nil, selector.matcher.Matches, remove)
			return err
		}
		_, _, _, err := backend.CleanupURLAccounting(scope, 0, selector.matcher.Matches, remove)
		return err
	}
	if err = cleanup(true); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	// Deleting the legacy shadow row cannot decrement native counters again.
	if err = receiver.PurgeURL(ctx, blocked); err != nil {
		t.Fatal(err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal(counts, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 1 || native.Visited != 1 {
		t.Fatal(native, err)
	}
	if err = cleanup(false); err != nil {
		t.Fatal(err)
	}
	export, err := s.openURLReceiptSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer export.Close()
	remaining, done, err := export.Next(ctx, 128)
	if err != nil || !done || len(remaining) != 1 || remaining[0].Key != sha256.Sum256([]byte(allowed)) {
		t.Fatal(remaining, done, err)
	}
}

func TestLegacyURLReceiptsPartitionAcrossPhysicalShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			root := t.TempDir()
			layout, err := NewLayout(root, shards)
			if err != nil {
				t.Fatal(err)
			}
			var input []report.URLReceipt
			for i := 0; i < 64; i++ {
				host := fmt.Sprintf("sub%d.site%d.test", i%2, i/2)
				uri := "http://" + host + "/page"
				input = append(input, report.URLReceipt{Key: sha256.Sum256([]byte(uri)), Host: host, Visited: i%2 == 0})
			}
			input = append(input, report.URLReceipt{Key: sha256.Sum256([]byte("http://[2001:db8::1]/page")), Host: "2001:db8::1"})
			sort.Slice(input, func(i, j int) bool { return bytes.Compare(input[i].Key[:], input[j].Key[:]) < 0 })
			expectedHash := sha256.New()
			for _, r := range input {
				report.HashURLReceipt(expectedHash, r)
			}
			var output []report.URLReceipt
			var known, visited uint64
			for i, owner := range layout.Shards {
				store, err := OpenSpineStore(owner.Path, owner.Token, layout.Buckets(i), 8/shards, policy)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { store.Close() })
				var rows []report.URLReceipt
				for _, r := range input {
					if layout.Owner(site.Key(r.Host)) == i {
						rows = append(rows, r)
					}
				}
				if len(rows) > 0 {
					importer, err := store.newURLReceiptImporter("snapshot", policy.DestinationDigest())
					if err != nil {
						t.Fatal(err)
					}
					if err = importer.Import(ctx, rows); err != nil {
						t.Fatal(err)
					}
				}
				counts, err := store.readURLCounts(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				known += counts.Known
				visited += counts.Visited
				view, err := store.openURLReceiptSnapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				batch, done, err := view.Next(ctx, 128)
				view.Close()
				if err != nil || !done {
					t.Fatal(done, err)
				}
				output = append(output, batch...)
			}
			if known != 65 || visited != 32 {
				t.Fatal(known, visited)
			}
			sort.Slice(output, func(i, j int) bool { return bytes.Compare(output[i].Key[:], output[j].Key[:]) < 0 })
			actual := sha256.New()
			for _, r := range output {
				report.HashURLReceipt(actual, r)
			}
			if !bytes.Equal(expectedHash.Sum(nil), actual.Sum(nil)) {
				t.Fatal("sharding changed receipt membership or counts")
			}
		})
	}
}
