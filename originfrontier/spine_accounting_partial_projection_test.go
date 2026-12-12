package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// The production-shaped failure has more local visited receipts than the
// receiver has acknowledged. Cleanup must subtract only committed effects,
// including when the remaining outbox is spread across several events.
func TestSpineURLAccountingPurgePartiallyProjectedHost(t *testing.T) {
	for _, keyOrder := range []bool{false, true} {
		for _, hotFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("key-order=%t/hot-first=%t", keyOrder, hotFirst), func(t *testing.T) {
				ctx := context.Background()
				_, policy, _ := originTestStore(t)
				root := t.TempDir()
				s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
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
				commit := func(id string, first, last, visitedFirst, visitedLast int) {
					t.Helper()
					input := NativeEffects{AccountURLs: true, Identity: id}
					for i := first; i < last; i++ {
						input.Edges = append(input.Edges, report.URL{URI: fmt.Sprintf("http://blocked.test/%d", i)})
					}
					for i := visitedFirst; i < visitedLast; i++ {
						input.Visited = append(input.Visited, fmt.Sprintf("http://blocked.test/%d", i))
					}
					if _, err := s.CommitEffects(ctx, input); err != nil {
						t.Fatal(err)
					}
				}
				commit("baseline", 0, 24, 0, 3)
				if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
					t.Fatal(err)
				}
				commit("later-visits", 24, 25, 3, 25)
				commit("later-discoveries-a", 25, 57, 0, 0)
				commit("later-discoveries-b", 57, 83, 0, 0)
				counts, err := receiver.Counts(ctx)
				if err != nil || counts.Known != 24 || counts.Visited != 3 {
					t.Fatal(counts, err)
				}
				_, err = policy.Trigger("http://blocked.test/0", "synthetic", "crawl", "run", 0)
				if !errors.Is(err, protection.ErrBlocked) {
					t.Fatal(err)
				}
				backend := &SpinePageBackend{Store: s}
				match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
				if hotFirst {
					var cursor uint64
					for {
						next, _, done, err := backend.CleanupMetadata(ctx, cursor, match, true)
						if err != nil {
							t.Fatal(err)
						}
						cursor = next
						if done {
							break
						}
					}
					if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
						t.Fatal(err)
					}
				}
				// The cleanup operation may be interrupted after hot redaction but
				// before the cold receipt cursor reaches this host.
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				s, err = OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
					t.Fatal(err)
				}
				backend = &SpinePageBackend{Store: s}
				var cursor uint64
				var keyCursor []byte
				for {
					var done bool
					if keyOrder {
						keyCursor, _, done, err = backend.cleanupURLAccountingByKey(ctx, keyCursor, match, true)
					} else {
						cursor, _, done, err = backend.CleanupURLAccounting(ctx, cursor, match, true)
					}
					if err != nil {
						t.Fatal(err)
					}
					if done {
						break
					}
				}
				for i := 0; i < 10; i++ {
					if !hotFirst {
						var hotCursor uint64
						for {
							next, _, done, err := backend.CleanupMetadata(ctx, hotCursor, match, true)
							if err != nil {
								t.Fatal(err)
							}
							hotCursor = next
							if done {
								break
							}
						}
					}
					_, remaining, err := s.ProjectReportPass(ctx, receiver, "native/one")
					if err != nil {
						t.Fatal(err)
					}
					if remaining == 0 {
						break
					}
				}
				counts, err = receiver.Counts(ctx)
				if err != nil || counts.Known != 0 || counts.Visited != 0 {
					t.Fatal(counts, err)
				}
				native, err := s.readURLCounts(ctx, "")
				if err != nil || native.Known != 0 || native.Visited != 0 {
					t.Fatal(native, err)
				}
			})
		}
	}
}
