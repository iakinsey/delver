package originfrontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestSequentialReceiptCleanupDeletedCursorRestartAndFailure(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "spine")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	for start := 0; start < 300; start += 100 {
		input := NativeEffects{Identity: fmt.Sprint(start)}
		for i := start; i < start+100; i++ {
			host := "blocked.test"
			if i%3 == 0 {
				host = "allowed.test"
			}
			uri := fmt.Sprintf("http://%s/%d", host, i)
			input.Edges = append(input.Edges, report.URL{URI: uri})
			if i%2 == 0 {
				input.Visited = append(input.Visited, uri)
			}
		}
		if err = accountingEffect(s, input); err != nil {
			t.Fatal(err)
		}
	}
	b := &SpinePageBackend{Store: s}
	match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
	if _, _, _, err = b.cleanupURLAccountingByKey(ctx, nil, match, false); err == nil {
		t.Fatal("verification accepted matching retained receipts")
	}
	s.commitBatch = func(*pebble.Batch) error { return errors.New("synthetic commit failure") }
	if cursor, n, done, err := b.cleanupURLAccountingByKey(ctx, nil, match, true); err == nil || len(cursor) != 0 || n != 0 || done {
		t.Fatal("failed commit advanced cleanup", cursor, n, done, err)
	}
	// A failed synchronous commit fences the owner. Recovery must reopen its
	// durable state, not clear the error and continue from an uncertain write.
	s.Close()
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	cursor, n, done, err := b.cleanupURLAccountingByKey(ctx, nil, match, true)
	if err != nil || len(cursor) != 33 || n != 128 || done {
		t.Fatal(cursor, n, done, err)
	}
	// Delete the exclusive cursor too, regardless of which host hash sorted
	// last in the page. The next seek must neither skip nor repeat its neighbor.
	if raw, closer, err := s.db.Get(cursor); err == nil {
		var receipt nativeURLReceipt
		err = json.Unmarshal(raw, &receipt)
		closer.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err = b.cleanupURLAccountingByKey(ctx, nil, func(uri string) bool { return uri == receipt.URI }, true); err != nil {
			t.Fatal(err)
		}
	} else if !errors.Is(err, pebble.ErrNotFound) {
		t.Fatal(err)
	}
	if _, closer, err := s.db.Get(cursor); !errors.Is(err, pebble.ErrNotFound) {
		if closer != nil {
			closer.Close()
		}
		t.Fatal("cursor still exists", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	b.Store = s
	total := n
	for !done {
		next, scanned, finished, err := b.cleanupURLAccountingByKey(ctx, cursor, match, true)
		if err != nil || scanned > 128 || !finished && bytes.Compare(next, cursor) <= 0 {
			t.Fatal("invalid bounded progress", scanned, finished, err)
		}
		total += scanned
		cursor, done = next, finished
	}
	if total != 300 {
		t.Fatal("receipt skipped or repeated", total)
	}
	if _, _, _, err := b.cleanupURLAccountingByKey(ctx, nil, match, false); err != nil {
		t.Fatal(err)
	}
	counts, err := s.readURLCounts(ctx, "blocked.test")
	if err != nil || counts.Known != 0 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
	if _, _, _, err := b.cleanupURLAccountingByKey(ctx, []byte("invalid"), match, true); err == nil {
		t.Fatal("invalid cursor accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, n, done, err := b.cleanupURLAccountingByKey(cancelled, nil, match, true); !errors.Is(err, context.Canceled) || n != 0 || done {
		t.Fatal("cancelled scan advanced", n, done, err)
	}
}
