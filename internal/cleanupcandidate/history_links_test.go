package cleanupcandidate

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
)

func TestHistoryCleanupKeepsHardLinkedDestinationsIndependent(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "one.jsonl"), filepath.Join(root, "two.jsonl")
	if err := os.WriteFile(a, []byte("{\"uri\":\"http://blocked.test/\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
	ctx := WithHistoryCleanup(context.Background())
	match := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	for _, path := range []string{a, b} {
		if err := CleanHistoryOnce(ctx, path, func() error { return protection.RewriteJSONL(ctx, path, match) }); err != nil {
			t.Fatal(err)
		}
		if err := protection.VerifyJSONL(ctx, path, match); err != nil {
			t.Fatal("hard-linked copy was skipped", path, err)
		}
	}
}
