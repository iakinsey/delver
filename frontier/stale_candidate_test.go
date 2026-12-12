package frontier

import (
	"context"
	"errors"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

func TestCompletedReservationHintDoesNotResurrectWork(t *testing.T) {
	s, err := OpenStore(StoreParams{Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err = s.Admit(ctx, message.FetcherRequest{URI: "https://finished.test/page"}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Candidates(ctx, "breadth_first", "", 1)
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	hint := rows[0]
	reserved, err := s.Reserve(ctx, hint)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Published(reserved); err != nil {
		t.Fatal(err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: reserved.Request, Success: true, HTTPCode: 200}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Counts()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Reserve(ctx, hint); !errors.Is(err, ErrStaleCandidate) {
		t.Fatal("completed hint should be rejected without a storage error", err)
	}
	done, err := s.ReserveBatch(ctx, []Candidate{hint})
	if len(done) != 0 || !errors.Is(err, ErrStaleCandidate) {
		t.Fatal(done, err)
	}
	after, err := s.Counts()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"pending_and_active", "reserved", "dispatched", "terminal_outcomes"} {
		if before[key] != after[key] {
			t.Fatal("stale hint changed durable state", key, before[key], after[key])
		}
	}
}
