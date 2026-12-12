package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJSONLCleanupNamesMalformedResultsAndPreservesRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	valid := "{\"uri\":\"http://blocked.test/\"}\n{\"uri\":\"http://safe.test/\"}\n"
	original := valid + "synthetic invalid purge fixture\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	created, err := NewJSONLWorker(JSONLParams{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	w := created.(*jsonlWorker)
	defer w.OnComplete()
	match := func(uri string) bool { return uri == "http://blocked.test/" }
	err = w.PurgeMatching(context.Background(), match)
	var syntax *json.SyntaxError
	if err == nil || !strings.Contains(err.Error(), "purge results") || !errors.As(err, &syntax) {
		t.Fatal("cleanup lost destination context or the underlying error", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != original {
		t.Fatal("failed cleanup changed the original", err)
	}
	if err := os.WriteFile(path, []byte(valid), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.PurgeMatching(context.Background(), match); err != nil {
		t.Fatal(err)
	}
	if err := w.VerifyNoMatches(context.Background(), match); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "blocked.test") || !strings.Contains(string(raw), "safe.test") {
		t.Fatal("retry lost unrelated records or retained blocked records", err)
	}
}
