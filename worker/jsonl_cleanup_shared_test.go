package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/internal/cleanupcandidate"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestCandidateSharedHistoryCleanupScansOnceRefreshesEveryWriterAndStillVerifies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	if err := os.WriteFile(path, []byte("{\"uri\":\"http://blocked.test/\"}\n{\"uri\":\"http://safe.test/one\"}\n{\"uri\":\"http://safe.test/two\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var writers []*jsonlWorker
	for range 2 {
		created, err := NewJSONLWorker(JSONLParams{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		w := created.(*jsonlWorker)
		defer w.OnComplete()
		writers = append(writers, w)
	}
	var scanned, purged int64
	ctx := protection.WithCleanupReporter(cleanupcandidate.WithHistoryCleanup(context.Background()), func(n int64) { scanned += n })
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	for i, w := range writers {
		before := scanned
		if err := candidatePurgeSharedJSONL(ctx, w, match); err != nil {
			t.Fatal(err)
		}
		purged += scanned - before
		analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://safe.test/new-" + string(rune('a'+i))}, Success: true, HTTPCode: 200}}
		m, err := types.NewMessage(analysis, types.CompositeAnalysisType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.OnMessage(m); err != nil {
			t.Fatal(err)
		}
		if err := w.VerifyNoMatches(ctx, match); err != nil {
			t.Fatal(err)
		}
	}
	if purged != 3 {
		t.Fatal("shared destination was scanned repeatedly", purged)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "blocked.test") || len(strings.Split(strings.TrimSpace(string(raw)), "\n")) != 4 {
		t.Fatal("cleanup lost unrelated appends or retained a blocked record", err)
	}
	// Verification remains independent: even a nonconforming external writer
	// cannot make the successful-cleanup memo conceal a later matching record.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("{\"uri\":\"http://blocked.test/late\"}\n")
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	if err := writers[1].VerifyNoMatches(ctx, match); err == nil {
		t.Fatal("final verification was incorrectly memoized")
	}
	if err := writers[1].PurgeMatching(cleanupcandidate.WithHistoryCleanup(context.Background()), match); err != nil {
		t.Fatal(err)
	}
	if err := writers[0].VerifyNoMatches(context.Background(), match); err != nil {
		t.Fatal(err)
	}
}

// This wrapper retains the rejected experiment for ordinary Go test runners;
// every real writer still refreshes, including a writer whose scan was shared.
func candidatePurgeSharedJSONL(ctx context.Context, w *jsonlWorker, match func(string) bool) error {
	err := cleanupcandidate.CleanHistoryOnce(ctx, w.writer.Path(), func() error { return w.PurgeMatching(ctx, match) })
	return errors.Join(err, w.RefreshHistory())
}
