package originfrontier

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSequentialJournalReopenAndTornTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frontier.log")
	ctx := context.Background()
	a, err := OpenActor(path, 8, JournalOptions{MaxVolatileWork: 128, SyncInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 1000; i++ {
		host := fmt.Sprintf("site-%d.test", i%20)
		if _, err = a.Offer(ctx, []Work{{ID: uint64(i), URL: fmt.Sprintf("https://%s/%d", host, i), Origin: host, Site: host, Depth: i % 9}}); err != nil {
			t.Fatal(err)
		}
	}
	ids := make([]uint64, 100)
	for i := range ids {
		ids[i] = uint64(i + 1)
	}
	if _, err = a.Remove(ctx, ids); err != nil {
		t.Fatal(err)
	}
	if err = a.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	file.Write([]byte{20, 0, 0})
	file.Close()
	a, err = OpenActor(path, 8, JournalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop(ctx)
	count := 0
	for {
		rows, err := a.Window(ctx, BreadthFirst, 128, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		var next []uint64
		for _, row := range rows {
			if row.ID <= 100 {
				t.Fatal("removed work resurrected", row.ID)
			}
			next = append(next, row.ID)
		}
		count += len(rows)
		if _, err = a.Remove(ctx, next); err != nil {
			t.Fatal(err)
		}
	}
	if count != 900 {
		t.Fatal("lost committed work", count)
	}
}

type blockedSync struct{ started, release chan struct{} }

func (f *blockedSync) Write(b []byte) (int, error) { return len(b), nil }
func (f *blockedSync) Close() error                { return nil }
func (f *blockedSync) Sync() error {
	select {
	case f.started <- struct{}{}:
	default:
	}
	<-f.release
	return nil
}
func TestQueriesRemainAvailableDuringSyncAndMutationBackpressure(t *testing.T) {
	sink := &blockedSync{started: make(chan struct{}, 1), release: make(chan struct{})}
	options, _ := defaultJournalOptions(JournalOptions{SyncInterval: time.Millisecond, MaxVolatileWork: 128})
	journal := &diskJournal{input: make(chan journalWrite, 128), stop: make(chan struct{}), done: make(chan struct{}), synced: make(chan uint64, 1)}
	go journal.run(sink, options.SyncInterval, 0)
	a := startActor(8, NewCore(), journal, options, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	released := false
	defer func() {
		if !released {
			close(sink.release)
		}
		a.Stop(context.Background())
	}()
	for i := 1; i <= 128; i++ {
		_, err := a.Offer(ctx, []Work{{ID: uint64(i), URL: fmt.Sprintf("https://a.test/%d", i), Origin: "a.test", Site: "a.test"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-sink.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	offered := make(chan error, 1)
	go func() {
		_, err := a.Offer(ctx, []Work{{ID: 129, URL: "https://a.test/129", Origin: "a.test", Site: "a.test"}})
		offered <- err
	}()
	// Sync remains deliberately blocked throughout this query, and all volatile
	// credits are occupied. No storage callback runs on the scheduling owner.
	rows, err := a.Window(ctx, BreadthFirst, 128, nil)
	if err != nil || len(rows) != 128 {
		t.Fatal(len(rows), err)
	}
	select {
	case err := <-offered:
		t.Fatal("exceeded volatile mutation bound", err)
	default:
	}
	close(sink.release)
	released = true
	select {
	case err := <-offered:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
