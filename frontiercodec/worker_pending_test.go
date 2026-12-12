package frontiercodec

import (
	"context"
	"fmt"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

// Pending is a complete export, not the origin-head directory used by refill.
// Multiple URLs from the same origin must survive pagination and deleted seeks.
func TestWorkerPendingExportsSiblingsAndSurvivesConsumedCursor(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s := workerStoreFixture(t, shards, 16, 16)
			ctx := context.Background()
			for i := 0; i < 7; i++ {
				if err := s.Admit(ctx, message.FetcherRequest{URI: fmt.Sprintf("https://same.example.test/%d", i)}); err != nil {
					t.Fatal(err)
				}
			}
			first, cursor, err := s.Pending(ctx, "", 2)
			if err != nil || len(first) != 2 {
				t.Fatal(len(first), err)
			}
			reserved, err := s.Reserve(ctx, first[1])
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Published(reserved); err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, c := range first {
				seen[c.Request.URI] = true
			}
			for pass := 0; pass < 10; pass++ {
				rows, next, err := s.Pending(ctx, cursor, 2)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range rows {
					if seen[c.Request.URI] {
						t.Fatal("duplicate pending export", c.Request.URI)
					}
					seen[c.Request.URI] = true
				}
				cursor = next
				if len(rows) == 0 {
					break
				}
			}
			if len(seen) != 7 {
				t.Fatal("origin siblings omitted", len(seen))
			}
			all, _, err := s.Pending(ctx, "", 128)
			if err != nil || len(all) != 6 {
				t.Fatal("dispatched entry retained in export", len(all), err)
			}
		})
	}
}
