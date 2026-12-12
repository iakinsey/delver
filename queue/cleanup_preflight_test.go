package queue

import (
	"context"
	"encoding/json"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCleanCrawlPurgeScanDoesNotHoldPublicationWriter(t *testing.T) {
	raw, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "clean-scan", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	q := raw.(*crawlQueue)
	defer q.Close()
	if err = q.Put(crawlRequest(t, "https://existing.test/page"), 0); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	match := func(string) bool { once.Do(func() { close(entered); <-release }); return false }
	done := make(chan error, 1)
	go func() { done <- q.PurgeMatching(context.Background(), match) }()
	<-entered
	published := make(chan error, 1)
	go func() { published <- q.Put(crawlRequest(t, "https://unrelated.test/page"), 0) }()
	var publishErr error
	select {
	case publishErr = <-published:
	case <-time.After(time.Second):
		publishErr = context.DeadlineExceeded
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if publishErr != nil {
		t.Fatal("unrelated publication waited for purge matching", publishErr)
	}
}

func TestCleanPurgeRechecksConcurrentRecordChange(t *testing.T) {
	raw, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "changed-scan", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	q := raw.(*crawlQueue)
	defer q.Close()
	ctx := context.Background()
	m := crawlRequest(t, "https://allowed.test/page")
	if err = q.Put(m, 0); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	matcher := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	match := func(raw string) bool { once.Do(func() { close(entered); <-release }); return matcher(raw) }
	done := make(chan error, 1)
	go func() { done <- q.PurgeMatching(ctx, match) }()
	<-entered
	key, err := q.key(m)
	if err != nil {
		t.Fatal(err)
	}
	err = q.update(ctx, func(tx *badger.Txn) error {
		item, e := tx.Get(key)
		if e != nil {
			return e
		}
		var row crawlRecord
		if e = item.Value(func(raw []byte) error { return json.Unmarshal(raw, &row) }); e != nil {
			return e
		}
		var request message.FetcherRequest
		if e = json.Unmarshal(row.Message.Message, &request); e != nil {
			return e
		}
		request.Origin = "https://blocked.test/source"
		row.Message.Message, e = json.Marshal(request)
		if e != nil {
			return e
		}
		encoded, e := json.Marshal(row)
		if e != nil {
			return e
		}
		return tx.Set(key, encoded)
	})
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if err = q.VerifyNoMatches(ctx, matcher); err != nil {
		t.Fatal("stale clean snapshot hid new reference", err)
	}
	if q.Len() != 1 {
		t.Fatal("unrelated request lost", q.Len())
	}
}

func TestCleanPurgeByteBudgetDoesNotPretendEndOfDatabase(t *testing.T) {
	raw, err := NewCrawlQueue(CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "byte-budget", MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	q := raw.(*crawlQueue)
	defer q.Close()
	ctx := context.Background()
	large, _ := json.Marshal(map[string]string{"padding": strings.Repeat("x", (2<<20)+1)})
	if err = q.update(ctx, func(tx *badger.Txn) error {
		for _, key := range []string{"aux/00", "aux/01"} {
			if e := tx.Set([]byte(key), large); e != nil {
				return e
			}
		}
		return tx.Set([]byte("aux/02"), []byte(`{"uri":"https://blocked.test/page"}`))
	}); err != nil {
		t.Fatal(err)
	}
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	if err = q.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = q.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal("byte-limited batch skipped remaining records", err)
	}
}
