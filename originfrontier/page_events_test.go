package originfrontier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestPageEventsDurableReplayAndBoundedReads(t *testing.T) {
	_, p, _ := originTestStore(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "events.sqlite")
	open := func() *PageEvents {
		s, err := OpenPageEvents(ctx, path, "owner", allTestBuckets(), 4, p)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	work := make([]Work, 128)
	for i := range work {
		work[i] = Work{ID: uint64(i + 1), URL: fmt.Sprintf("http://fixture.test/%d", i), Origin: "http://fixture.test", Site: "fixture.test", Depth: i}
	}
	e, err := s.Append(ctx, "delivery-1", work)
	if err != nil || e.Sequence != 1 {
		t.Fatal(e, err)
	}
	replay, err := s.Append(ctx, "delivery-1", work)
	if err != nil || replay.Sequence != e.Sequence {
		t.Fatal(replay, err)
	}
	different := append([]Work(nil), work...)
	different[0].Depth++
	if _, err = s.Append(ctx, "delivery-1", different); err == nil {
		t.Fatal("changed replay was accepted")
	}
	if _, err = s.Append(ctx, "delivery-2", work[:1]); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	rows, err := s.Read(ctx, 0)
	if err != nil || len(rows) != 1 || len(rows[0].Work) != 128 || rows[0].Work[127] != work[127] {
		t.Fatal(rows, err)
	}
	rows, err = s.Read(ctx, rows[0].Sequence)
	if err != nil || len(rows) != 1 || rows[0].Sequence != 2 {
		t.Fatal(rows, err)
	}
	if _, err = OpenPageEvents(ctx, path, "stale", allTestBuckets(), 4, p); !errors.Is(err, ErrFenced) {
		t.Fatal("stale owner accepted", err)
	}
}

func TestPageEventsProtectionAndOwnership(t *testing.T) {
	_, p, _ := originTestStore(t)
	ctx := context.Background()
	w := Work{URL: "http://allowed.test/", Origin: "http://allowed.test", Site: "allowed.test", Source: "http://blocked.test/"}
	s, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "events.sqlite"), "owner", []int{readyBucket(w.Site, 4096)}, 4, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = p.Trigger(w.Source, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	e, err := s.Append(ctx, "page-1", []Work{w})
	if err != nil || e.Work[0].Source != "" {
		t.Fatal(e, err)
	}
	wrong := Work{URL: "http://different.test/", Origin: "http://different.test", Site: "different.test"}
	if readyBucket(w.Site, 4096) == readyBucket(wrong.Site, 4096) {
		t.Fatal("fixture bucket collision")
	}
	if _, err = s.Append(ctx, "wrong-owner", []Work{wrong}); !errors.Is(err, ErrFenced) {
		t.Fatal(err)
	}
	if _, err = p.Trigger(w.URL, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if _, err = s.Append(ctx, "page-2", []Work{w}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked write persisted", err)
	}
	rows, err := s.Read(ctx, 1)
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if _, err = s.Append(ctx, "oversized", make([]Work, 129)); err == nil {
		t.Fatal("unbounded batch accepted")
	}
}

func TestPageEventCleanupPreservesAllowedChildrenAndCannotBeReplayedBack(t *testing.T) {
	_, p, _ := originTestStore(t)
	ctx := context.Background()
	s, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "events.sqlite"), "owner", allTestBuckets(), 4, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	work := []Work{{URL: "http://blocked.test/a", Origin: "http://blocked.test", Site: "blocked.test"}, {URL: "http://allowed.test/a", Origin: "http://allowed.test", Site: "allowed.test", Source: "http://blocked.test/a"}}
	if _, err = s.Append(ctx, "page", work); err != nil {
		t.Fatal(err)
	}
	match := func(raw string) bool { return raw == "http://blocked.test/a" }
	if _, _, _, _, _, err = s.Cleanup(ctx, 0, match, false); err == nil {
		t.Fatal("verification ignored managed copy")
	}
	cursor, scanned, deleted, rewritten, _, err := s.Cleanup(ctx, 0, match, true)
	if err != nil || cursor != 1 || scanned != 2 || deleted != 1 || rewritten != 1 {
		t.Fatal(cursor, scanned, deleted, rewritten, err)
	}
	rows, err := s.Read(ctx, 0)
	if err != nil || len(rows) != 1 || len(rows[0].Work) != 2 || rows[0].Work[0].URL != "" || !pageSlotDone(rows[0].Completed, 0) || rows[0].Work[1].URL != work[1].URL || rows[0].Work[1].Source != "" {
		t.Fatal(rows, err)
	}
	// Even before a caller notices the policy change, the durable identity rejects
	// an old payload rather than recreating a physically removed reference.
	if _, err = s.Append(ctx, "page", work); err == nil {
		t.Fatal("replayed purged metadata")
	}
	_, _, _, _, done, err := s.Cleanup(ctx, cursor, match, false)
	if err != nil || !done {
		t.Fatal(done, err)
	}
}

func TestPageSlotsDurableIdempotenceAndPurgeDoesNotRenumber(t *testing.T) {
	_, p, _ := originTestStore(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "events.sqlite")
	open := func() *PageEvents {
		s, err := OpenPageEvents(ctx, path, "owner", allTestBuckets(), 4, p)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	work := admissionFixture(128)
	event, err := s.Append(ctx, "delivery", work)
	if err != nil {
		t.Fatal(err)
	}
	if all, err := s.Complete(ctx, event.Sequence, []int{0, 127, 0}); err != nil || all {
		t.Fatal(all, err)
	}
	if _, err = s.Complete(ctx, event.Sequence, []int{1, 128}); err == nil {
		t.Fatal("accepted out-of-range slot")
	}
	s.Close()
	s = open()
	defer s.Close()
	replay, err := s.Append(ctx, "delivery", work)
	if err != nil || !pageSlotDone(replay.Completed, 0) || !pageSlotDone(replay.Completed, 127) || pageSlotDone(replay.Completed, 1) {
		t.Fatal(replay, err)
	}
	match := func(raw string) bool { return raw == work[4].URL }
	if _, _, _, _, _, err = s.Cleanup(ctx, 0, match, true); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Read(ctx, 0)
	if err != nil || len(rows) != 1 || len(rows[0].Work) != 128 || rows[0].Work[4].URL != "" || !pageSlotDone(rows[0].Completed, 4) || rows[0].Work[5].URL != work[5].URL {
		t.Fatal(rows, err)
	}
	// An outstanding completion still names its original slot after purge.
	if _, err = s.Complete(ctx, event.Sequence, []int{5}); err != nil {
		t.Fatal(err)
	}
	rows, err = s.Read(ctx, 0)
	if err != nil || !pageSlotDone(rows[0].Completed, 5) || pageSlotDone(rows[0].Completed, 6) {
		t.Fatal(rows, err)
	}
}

func TestPageDeliveryOutboxSurvivesRestartAndCompletionIsAtomic(t *testing.T) {
	_, p, _ := originTestStore(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "events.sqlite")
	open := func() *PageEvents {
		s, err := OpenPageEvents(ctx, path, "owner", allTestBuckets(), 4, p)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	event, err := s.Append(ctx, "source", admissionFixture(2))
	if err != nil {
		t.Fatal(err)
	}
	out, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: event.Work[0].URL}, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SaveDelivery(ctx, event.Sequence, 0, "fetch-message", []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	outputs, saved, _, err := s.LoadDelivery(ctx, event.Sequence, 0, "fetch-message")
	if err != nil || !saved || len(outputs) != 1 || string(outputs[0].Message) != string(out.Message) {
		t.Fatal(outputs, saved, err)
	}
	if _, _, _, err = s.LoadDelivery(ctx, event.Sequence, 0, "different"); err == nil {
		t.Fatal("conflicting delivery read outbox")
	}
	if _, err = s.Complete(ctx, event.Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	if _, saved, _, err = s.LoadDelivery(ctx, event.Sequence, 0, "fetch-message"); err != nil || saved {
		t.Fatal("completed outbox survived", saved, err)
	}
	if err = s.SaveDelivery(ctx, event.Sequence, 0, "fetch-message", []types.Message{out}); err == nil {
		t.Fatal("completion resurrected outbox")
	}
}

func TestPageViewsRemainAvailableDuringWriterTransaction(t *testing.T) {
	_, p, _ := originTestStore(t)
	ctx := context.Background()
	s, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "events.sqlite"), "owner", allTestBuckets(), 4, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	event, err := s.Append(ctx, "source", admissionFixture(2))
	if err != nil {
		t.Fatal(err)
	}
	ready, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- s.transact(ctx, func(tx *sql.Tx) error {
			if _, err := tx.Exec("UPDATE page_totals SET pending=pending WHERE id=1"); err != nil {
				return err
			}
			close(ready)
			<-release
			return nil
		})
	}()
	<-ready
	var once sync.Once
	unblock := func() { once.Do(func() { close(release); <-finished }) }
	defer unblock()
	readDone := make(chan error, 1)
	go func() {
		frames, err := s.Read(ctx, 0)
		if err == nil && (len(frames) != 1 || frames[0].Sequence != event.Sequence) {
			err = errors.New("WAL view changed")
		}
		if err == nil {
			_, err = s.Counters(ctx)
		}
		readDone <- err
	}()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("page reads queued behind writer")
	}
	if _, err = s.read.Exec("UPDATE page_totals SET pending=0"); err == nil {
		t.Fatal("page reader can mutate storage")
	}
	unblock()
	var a, b int
	if err = s.db.QueryRow("PRAGMA cache_size").Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err = s.read.QueryRow("PRAGMA cache_size").Scan(&b); err != nil {
		t.Fatal(err)
	}
	if a >= 0 || b >= 0 || -a-2*b != 4*1024 {
		t.Fatal("reader multiplied cache budget", a, b)
	}
}

func TestPageStatusCountersDoNotWaitForColdReader(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	p, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "events.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	began, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		finished <- p.view(ctx, func(tx *sql.Tx) error {
			var version int
			if err := tx.QueryRow("SELECT version FROM page_format").Scan(&version); err != nil {
				return err
			}
			close(began)
			<-release
			return nil
		})
	}()
	<-began
	var once sync.Once
	unblock := func() { once.Do(func() { close(release); <-finished }) }
	defer unblock()
	result := make(chan error, 1)
	go func() { _, err := p.Counters(ctx); result <- err }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("status queued behind cold page reader")
	}
}

func TestPageCancelledReadCanResume(t *testing.T) {
	_, policy, _ := originTestStore(t)
	p, err := OpenPageEvents(context.Background(), filepath.Join(t.TempDir(), "events.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for i := 0; i < 50; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		err = p.view(ctx, func(tx *sql.Tx) error { cancel(); return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled read: %v", err)
		}
	}
	if _, err = p.Counters(context.Background()); err != nil {
		t.Fatal("reader did not recover", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pageTransactionError(ctx, sql.ErrTxDone); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := pageTransactionError(context.Background(), sql.ErrTxDone); !errors.Is(err, sql.ErrTxDone) {
		t.Fatal("unexpected transaction failure hidden", err)
	}
}
