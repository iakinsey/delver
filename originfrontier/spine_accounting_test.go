package originfrontier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// Test-only coupling proves that accounting can join the existing effect
// transaction. No runtime configuration enables this unfinished prototype.
func accountingEffect(s *SpineStore, e NativeEffects) error {
	request, refs, _, err := s.prepareNativeEffects(e)
	if err != nil {
		return err
	}
	observations := make([]nativeURLObservation, 0, len(e.Edges)+len(e.Visited))
	for _, edge := range e.Edges {
		observations = append(observations, nativeURLObservation{URI: edge.URI})
	}
	for _, uri := range e.Visited {
		observations = append(observations, nativeURLObservation{URI: uri, Responded: true})
	}
	apply := request.apply
	request.apply = func(v *spineView, b *pebble.Batch) error {
		if err := apply(v, b); err != nil {
			return err
		}
		return s.prepareURLObservations(v, b, observations)
	}
	return s.policy.GuardMany(refs, func() error { return s.submit(context.Background(), request).err })
}
func TestSpineURLAccountingSharesEffectsCommitAndRestart(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	commits := 0
	s.commitBatch = func(b *pebble.Batch) error { commits++; return b.Commit(pebble.Sync) }
	e := NativeEffects{Identity: "first", Edges: []report.URL{{URI: "http://a.test/a"}, {URI: "http://a.test/b"}, {URI: "http://a.test/a"}}, Visited: []string{"http://a.test/a"}}
	if err = accountingEffect(s, e); err != nil {
		t.Fatal(err)
	}
	if commits != 1 {
		t.Fatal("accounting added a sync", commits)
	}
	count, err := s.readURLCounts(context.Background(), "")
	if err != nil || count.Known != 2 || count.Visited != 1 || count.Next != 2 {
		t.Fatal(count, err)
	}
	if err = accountingEffect(s, e); err != nil || commits != 1 {
		t.Fatal("replay changed ledger", commits, err)
	}
	e.Identity = "later"
	e.Visited = []string{"http://a.test/b"}
	if err = accountingEffect(s, e); err != nil {
		t.Fatal(err)
	}
	if s.view.Load().accountingWrites != nil {
		t.Fatal("preparation cache leaked into committed view")
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	count, err = s.readURLCounts(context.Background(), "a.test")
	if err != nil || count.Known != 2 || count.Visited != 2 {
		t.Fatal(count, err)
	}
	events, err := s.ReportEffects(context.Background(), 0, 128)
	if err != nil || len(events) != 2 {
		t.Fatal(len(events), err)
	}
}
func TestSpineURLAccountingGroupedDuplicates(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	calls := 0
	s.commitBatch = func(b *pebble.Batch) error {
		calls++
		if calls == 1 {
			close(entered)
			<-release
		}
		return b.Commit(pebble.Sync)
	}
	done := make(chan error, 21)
	go func() {
		done <- accountingEffect(s, NativeEffects{Identity: "gate", Edges: []report.URL{{URI: "http://a.test/gate"}}})
	}()
	<-entered
	for i := 0; i < 20; i++ {
		go func(i int) {
			done <- accountingEffect(s, NativeEffects{Identity: fmt.Sprint("group", i), Edges: []report.URL{{URI: "http://a.test/shared"}, {URI: fmt.Sprintf("http://a.test/%d", i)}}})
		}(i)
	}
	until := time.Now().Add(5 * time.Second)
	for len(s.writes) < 20 && time.Now().Before(until) {
		runtime.Gosched()
	}
	queued := len(s.writes)
	close(release)
	for i := 0; i < 21; i++ {
		if err = <-done; err != nil {
			t.Fatal(err)
		}
	}
	if queued != 20 {
		t.Fatal("failed to queue grouped reproduction", queued)
	}
	count, err := s.readURLCounts(context.Background(), "")
	if err != nil || count.Known != 22 || count.Next != 22 {
		t.Fatal("grouped duplicate counted repeatedly", count, err)
	}
	if calls >= 21 {
		t.Fatal("grouping was not exercised", calls)
	}
}

func TestSpineURLAccountingFailureAndProtectionPublishNothing(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := NativeEffects{Identity: "blocked", Edges: []report.URL{{URI: "http://blocked.test/"}}}
	_, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err = accountingEffect(s, e); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	boom := errors.New("injected shared WAL failure")
	s.commitBatch = func(*pebble.Batch) error { return boom }
	e.Identity = "failure"
	e.Edges[0].URI = "http://allowed.test/"
	if err = accountingEffect(s, e); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	counts, err := s.readURLCounts(context.Background(), "")
	if err != nil || counts.Known != 0 {
		t.Fatal(counts, err)
	}
	events, err := s.ReportEffects(context.Background(), 0, 128)
	if err != nil || len(events) != 0 {
		t.Fatal(events, err)
	}
}
func TestSpineURLAccountingPurgeDeletedCursorAndRestart(t *testing.T) {
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	for start := 0; start < 280; start += 128 {
		e := NativeEffects{Identity: fmt.Sprint("batch", start)}
		for i := start; i < min(280, start+128); i++ {
			e.Edges = append(e.Edges, report.URL{URI: fmt.Sprintf("http://a.test/%d", i)})
		}
		if err = accountingEffect(s, e); err != nil {
			t.Fatal(err)
		}
	}
	b := &SpinePageBackend{Store: s}
	match := func(uri string) bool { return strings.Contains(uri, "a.test") }
	if _, _, _, err = b.CleanupURLAccounting(context.Background(), 0, match, false); err == nil {
		t.Fatal("unremoved receipts accepted")
	}
	cursor, n, done, err := b.CleanupURLAccounting(context.Background(), 0, match, true)
	if err != nil || n != 128 || done {
		t.Fatal(cursor, n, done, err)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	for !done {
		next, _, finished, e := b.CleanupURLAccounting(context.Background(), cursor, match, true)
		if e != nil {
			t.Fatal(e)
		}
		if !finished && next <= cursor {
			t.Fatal("cleanup cursor stalled")
		}
		cursor, done = next, finished
	}
	counts, err := s.readURLCounts(context.Background(), "")
	if err != nil || counts.Known != 0 || counts.Visited != 0 || counts.Next != 280 {
		t.Fatal(counts, err)
	}
	if _, _, _, err = b.CleanupURLAccounting(context.Background(), 0, match, false); err != nil {
		t.Fatal(err)
	}
	raw, c, err := s.db.Get(nativeURLHost("a.test"))
	if err == nil {
		c.Close()
		t.Fatal("purged hostname counter remains", raw)
	}
	if !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestSpineURLAccountingEmptyCleanupDoesNotSync(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	commits := 0
	s.commitBatch = func(b *pebble.Batch) error { commits++; return b.Commit(pebble.Sync) }
	_, n, done, err := (&SpinePageBackend{Store: s}).CleanupURLAccounting(context.Background(), 0, func(string) bool { return true }, true)
	if err != nil || n != 0 || !done || commits != 0 {
		t.Fatal("empty optional namespace added a barrier", n, done, commits, err)
	}
}
func TestSpineURLAccountingMovementRetainsCountersAndFencesOwner(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "source"), "old", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := NativeEffects{Identity: "first", Edges: []report.URL{{URI: "http://a.test/a"}}, Visited: []string{"http://a.test/a"}}
	if err = accountingEffect(s, e); err != nil {
		t.Fatal(err)
	}
	before := spineMovementDigest(t, s)
	handoff, err := s.Freeze(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.Identity = "fenced"
	if err = accountingEffect(s, e); !errors.Is(err, ErrFenced) {
		t.Fatal("stale accounting writer admitted", err)
	}
	path := filepath.Join(root, "moved")
	if err = s.ExportFrozen(ctx, path, handoff); err != nil {
		t.Fatal(err)
	}
	moved, err := AdoptFrozenSpineStore(ctx, path, "new", handoff, 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	if after := spineMovementDigest(t, moved); before != after {
		t.Fatal("movement changed accounting namespace", before, after)
	}
	counts, err := moved.readURLCounts(ctx, "")
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal(counts, err)
	}
	e.Identity = "after-move"
	e.Edges = []report.URL{{URI: "http://a.test/b"}}
	e.Visited = nil
	if err = accountingEffect(moved, e); err != nil {
		t.Fatal(err)
	}
	counts, err = moved.readURLCounts(ctx, "")
	if err != nil || counts.Known != 2 || counts.Visited != 1 {
		t.Fatal(counts, err)
	}
}

func TestSpineURLAccountingDirectProjectionAndReplay(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	input := NativeEffects{AccountURLs: true, Identity: "delivery-one", Edges: []report.URL{{URI: "http://a.test/a"}, {URI: "http://a.test/b"}}, Visited: []string{"http://a.test/a"}}
	commits := 0
	s.commitBatch = func(b *pebble.Batch) error { commits++; return b.Commit(pebble.Sync) }
	if _, err = s.CommitEffects(ctx, input); err != nil || commits != 1 {
		t.Fatal("extra accounting boundary", commits, err)
	}
	events, _, err := s.ReadReportSource(ctx, 0, 128)
	if err != nil || len(events) != 1 || !events[0].AccountURLs || len(events[0].URLChanges) != 3 {
		t.Fatal(events, err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 1 {
		t.Fatal(counts, err)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	input.Identity = "delivery-two"
	input.Visited = []string{"http://a.test/b"}
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	counts, err = receiver.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal(counts, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != uint64(counts.Known) || native.Visited != uint64(counts.Visited) {
		t.Fatal(native, counts, err)
	}
}
func TestSpineURLAccountingFiltersUnprojectedBlockedChanges(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	_, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "input", Edges: []report.URL{{URI: "http://blocked.test/a"}, {URI: "http://allowed.test/a"}}, Visited: []string{"http://blocked.test/a", "http://allowed.test/a"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = policy.Trigger("http://blocked.test/a", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: s}
	match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
	if _, _, _, err = backend.CleanupMetadata(ctx, 0, match, true); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = backend.CleanupURLAccounting(ctx, 0, match, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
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
}

func TestSpineURLAccountingProjectedPurgeSurvivesRestartAndReplaysOnce(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	_, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "input", Edges: []report.URL{{URI: "http://allowed.test/a"}, {URI: "http://blocked.test/a", Origin: "http://allowed.test/a"}}, Visited: []string{"http://allowed.test/a", "http://blocked.test/a"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	_, err = policy.Trigger("http://blocked.test/a", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	backend := &SpinePageBackend{Store: s}
	match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
	if _, _, _, err = backend.CleanupURLAccounting(ctx, 0, match, true); err != nil {
		t.Fatal(err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 2 {
		t.Fatal("receiver changed before acknowledgment", counts, err)
	}
	events, _, err := s.readURLRemovalSource(ctx, 0)
	if err != nil || len(events) != 1 || len(events[0].URLRemovals) != 1 {
		t.Fatal(events, err)
	}
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	counts, err = receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 || counts.Hosts != 1 || counts.Edges != 0 {
		t.Fatal(counts, err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	counts, err = receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 1 {
		t.Fatal("duplicate removal", counts, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 1 || native.Visited != 1 {
		t.Fatal(native, err)
	}
}
func TestSpineURLAccountingPurgeDoesNotSubtractReusedHostID(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	_, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "first", Edges: []report.URL{{URI: "http://allowed.test/a"}, {URI: "http://blocked.test/a"}}, Visited: []string{"http://blocked.test/a"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	_, err = policy.Trigger("http://blocked.test/a", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, _, _, err = (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, func(uri string) bool { return strings.Contains(uri, "blocked.test") }, true); err != nil {
		t.Fatal(err)
	}
	if err = receiver.PurgeSite(ctx, "blocked.test"); err != nil {
		t.Fatal(err)
	}
	_, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "new-host", Edges: []report.URL{{URI: "http://new.test/a"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately receive the newer normal event before the independent
	// removal stream, so SQLite actually reuses the deleted highest host ID.
	updates, through, e := s.ReadReportSource(ctx, 1, 128)
	if e != nil {
		t.Fatal(e)
	}
	if _, err = receiver.ApplyReportSource(ctx, "native/one", 1, int64(through), updates); err != nil {
		t.Fatal(err)
	}
	if err = s.drainURLRemovals(ctx); err != nil {
		t.Fatal(err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 0 || counts.Hosts != 2 {
		t.Fatal("unrelated host changed", counts, err)
	}
	hosts, err := receiver.Search(ctx, "new.test", "", 20)
	if err != nil || len(hosts) != 1 || hosts[0].Known != 1 {
		t.Fatal(hosts, err)
	}
}
func TestSpineURLAccountingProjectedPurgeRequiresBlock(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "first", Edges: []report.URL{{URI: "http://allowed.test/a"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, func(string) bool { return true }, true); err == nil {
		t.Fatal("projected accounting deleted without protection fence")
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 1 {
		t.Fatal(native, err)
	}
}

func TestSpineURLAccountingPurgeJoinsPreviouslyAdmittedReportWrite(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	reportPath := filepath.Join(root, "report.sqlite")
	receiver, err := report.Open(reportPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "first", Edges: []report.URL{{URI: "http://blocked.test/a"}}, Visited: []string{"http://blocked.test/a"}}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- policy.Guard("http://blocked.test/a", func() error {
			close(entered)
			<-release
			// Fault fixture: this write was admitted before activation, so it may
			// finish afterward. Publish the same counters/checkpoint atomically.
			db, e := sql.Open("sqlite3", "file:"+reportPath+"?_journal_mode=WAL&_synchronous=FULL")
			if e != nil {
				return e
			}
			defer db.Close()
			tx, e := db.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			for _, query := range []string{`INSERT INTO hosts(name,known,visited) VALUES('blocked.test',1,1)`, `UPDATE meta SET known=1,visited=1 WHERE id=1`, `INSERT INTO progress(key,value) VALUES('native-report/native/one',1)`, `INSERT INTO progress(key,value) VALUES('native-url-accounting-mode',1)`} {
				if _, e = tx.ExecContext(ctx, query); e != nil {
					return e
				}
			}
			return tx.Commit()
		})
	}()
	<-entered
	_, err = policy.Trigger("http://blocked.test/a", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, protection.ErrBlocked) {
		close(release)
		t.Fatal(err)
	}
	cleanDone := make(chan error, 1)
	go func() {
		_, _, _, e := (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, func(uri string) bool { return strings.Contains(uri, "blocked.test") }, true)
		cleanDone <- e
	}()
	select {
	case e := <-cleanDone:
		close(release)
		<-writeDone
		t.Fatal("cleanup skipped registered write fence", e)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err = <-writeDone; err != nil {
		t.Fatal(err)
	}
	if err = <-cleanDone; err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 0 || counts.Visited != 0 || counts.Hosts != 0 {
		t.Fatal("late projection survived purge", counts, err)
	}
}

func TestSpineURLAccountingRemovalBypassesUnrelatedBlockedReportPrefix(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "initial", Edges: []report.URL{{URI: "http://a.test/a"}, {URI: "http://b.test/a"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	// This later positive event will be blocked before its receiver commit.
	if _, err = s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "pending-b", Visited: []string{"http://b.test/a"}}); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{"http://a.test/a", "http://b.test/a"} {
		if _, e := policy.Trigger(uri, "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
			t.Fatal(e)
		}
	}
	if _, _, _, err = (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, func(uri string) bool { return strings.Contains(uri, "a.test") }, true); err != nil {
		t.Fatal(err)
	}
	if err = s.drainURLRemovals(ctx); err != nil {
		t.Fatal("unrelated blocked prefix obstructed removal", err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
	after, err := receiver.ReportSourceCheckpoint(ctx, "native/one")
	if err != nil || after != 1 {
		t.Fatal("normal prefix was bypassed or falsely acknowledged", after, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 1 || native.Visited != 1 {
		t.Fatal("unrelated pending state changed", native, err)
	}
}
