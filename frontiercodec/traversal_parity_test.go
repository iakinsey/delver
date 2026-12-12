package frontiercodec

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// Compare complete selected URL sequences, not just index key encodings. The
// same existing selector operates on both implementations' bounded windows.
func TestNativeTraversalMatchesLegacyForEligibleOrigins(t *testing.T) {
	for _, strategy := range []string{"breadth_first", "depth_first", "host_diverse", "adaptive"} {
		for _, shards := range []int{1, 2, 4, 8} {
			t.Run(fmt.Sprintf("%s/%d", strategy, shards), func(t *testing.T) {
				ctx := context.Background()
				native := workerStoreFixture(t, shards, 256, 256)
				native.params.OriginDelay = frontier.Lifetime(time.Nanosecond)
				retention := frontier.DefaultRetention()
				retention.CompletedFor = 0
				retention.FailedFor = 0
				retention.DedupFor = 0
				legacy, err := frontier.OpenStore(frontier.StoreParams{Path: filepath.Join(t.TempDir(), "legacy"), Retention: retention, MaxPending: 256, MaxPendingPerOrigin: 256, OriginDelay: frontier.Lifetime(time.Nanosecond)})
				if err != nil {
					t.Fatal(err)
				}
				defer legacy.Close()
				legacy.SetProtection(native.policy)
				for i := 0; i < 28; i++ {
					r := message.FetcherRequest{URI: fmt.Sprintf("https://site%d.test/page/%d", i%7, i), Depth: (i * 3) % 5, Hops: i % 3}
					if err = legacy.Admit(ctx, r); err != nil {
						t.Fatal(err)
					}
					if err = native.Admit(ctx, r); err != nil {
						t.Fatal(err)
					}
				}
				last := ""
				for step := 0; step < 28; step++ {
					// The existing publisher advances the bounded delayed-origin
					// directory before selecting. Model that maintenance boundary
					// rather than treating an expired directory entry as a lost URL.
					if err = native.DrainRetries(ctx, 128); err != nil {
						t.Fatal(err)
					}
					old, err := legacy.Candidates(ctx, strategy, last, 128)
					if err != nil {
						t.Fatal(err)
					}
					next, err := native.Candidates(ctx, strategy, last, 128)
					if err != nil {
						t.Fatal(err)
					}
					if len(old) == 0 || len(next) == 0 {
						t.Fatal("runnable work disappeared", step, len(old), len(next))
					}
					scores, err := legacy.Scores(old)
					if err != nil {
						t.Fatal(err)
					}
					selectPolicy := frontier.Strategy(strategy)
					a := old[selectPolicy.Select(old, last, uint64(step), scores)]
					b := next[selectPolicy.Select(next, last, uint64(step), scores)]
					if a.Request.URI != b.Request.URI {
						t.Fatalf("selection %d differs: legacy=%s native=%s", step, a.Request.URI, b.Request.URI)
					}
					for _, pair := range []struct {
						store     frontier.FrontierStore
						candidate frontier.Candidate
					}{{legacy, a}, {native, b}} {
						c, err := pair.store.Reserve(ctx, pair.candidate)
						if err != nil {
							t.Fatal(err)
						}
						if err = pair.store.Published(c); err != nil {
							t.Fatal(err)
						}
						if err = pair.store.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}); err != nil {
							t.Fatal(err)
						}
					}
					last = util.SiteKey(a.Request.Host)
				}
			})
		}
	}
}
