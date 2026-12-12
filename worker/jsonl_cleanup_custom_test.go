package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/internal/cleanupcandidate"
	"github.com/iakinsey/delver/protection"
)

func TestSharedHistoryCleanupPreservesCustomMatcherSemantics(t *testing.T) {
	if err := sharedHistoryCustomMatcherFixture(t, false); err != nil {
		t.Fatal("shared-path cleanup skipped a participant with different storage semantics", err)
	}
}

func TestRejectedSharedHistoryCleanupCannotCoalesceCustomMatchers(t *testing.T) {
	if err := sharedHistoryCustomMatcherFixture(t, true); err == nil {
		t.Fatal("rejected path-only memo unexpectedly covered both storage predicates")
	}
}

func sharedHistoryCustomMatcherFixture(t *testing.T, candidate bool) error {
	path := filepath.Join(t.TempDir(), "mixed.jsonl")
	if err := os.WriteFile(path, []byte("{\"uri\":\"http://blocked.test/plain\"}\n{\"uri\":\"record:http://blocked.test/custom\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := protection.NewMatcher(nil, []protection.Target{{Site: "blocked.test"}}).Matches
	encoded := func(raw string) bool {
		return strings.HasPrefix(raw, "record:") && base(strings.TrimPrefix(raw, "record:"))
	}
	ctx := cleanupcandidate.WithHistoryCleanup(context.Background())
	for _, match := range []func(string) bool{encoded, base} {
		created, err := NewJSONLWorker(JSONLParams{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		w := created.(*jsonlWorker)
		var cleanupErr error
		if candidate {
			cleanupErr = candidatePurgeSharedJSONL(ctx, w, match)
		} else {
			cleanupErr = w.PurgeMatching(ctx, match)
		}
		if err := cleanupErr; err != nil {
			w.OnComplete()
			t.Fatal(err)
		}
		w.OnComplete()
	}
	return protection.VerifyJSONL(context.Background(), path, base)
}
