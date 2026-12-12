package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestCompletedSelectionHintIsAnOrdinaryRejection(t *testing.T) {
	for _, shards := range []int{1, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s := workerStoreFixture(t, shards, 8, 8)
			ctx := context.Background()
			s.clock = func() time.Time { return time.Unix(1800000000, 0) }
			uris := []string{"https://finished.test/page", "https://ready.test/page"}
			hints := make([]frontier.Candidate, 0, 2)
			for _, uri := range uris {
				if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
					t.Fatal(err)
				}
				_, r, found, err := s.lookup(ctx, uri)
				if err != nil || !found {
					t.Fatal(found, err)
				}
				hints = append(hints, r.Candidate)
			}
			done, err := s.Reserve(ctx, hints[0])
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Published(done); err != nil {
				t.Fatal(err)
			}
			if err = s.Outcome(message.FetcherResponse{FetcherRequest: done.Request, Success: true, HTTPCode: 200}); err != nil {
				t.Fatal(err)
			}
			prefix, err := s.ReserveBatch(ctx, hints)
			if len(prefix) != 0 || !errors.Is(err, frontier.ErrStaleCandidate) {
				t.Fatalf("completed hint was not a soft rejection: prefix=%d err=%v", len(prefix), err)
			}
			if s.HealthError() != nil {
				t.Fatal("stale hint poisoned storage health", s.HealthError())
			}
			ready, err := s.Reserve(ctx, hints[1])
			if err != nil {
				t.Fatal("ready suffix could not continue", err)
			}
			if err = s.Published(ready); err != nil {
				t.Fatal(err)
			}
			_, r, found, err := s.lookup(ctx, uris[0])
			if err != nil || !found || r.Candidate.Terminal == 0 {
				t.Fatal("completed work resurrected", r, found, err)
			}
		})
	}
}
