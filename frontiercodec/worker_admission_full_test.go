package frontiercodec

import (
	"context"
	"errors"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func TestFullFrontierDefersNewPreparationWithoutLosingStagedWork(t *testing.T) {
	s := workerStoreFixture(t, 4, 1, 1)
	ctx := context.Background()
	first := message.FetcherRequest{URI: "https://first.test/", Depth: 3}
	if err := s.Admit(ctx, first); err != nil {
		t.Fatal(err)
	}
	beforeSequence := s.sequenceNext
	next := message.FetcherRequest{URI: "https://next.test/"}
	op, err := s.prepareAdmission(ctx, next)
	if !errors.Is(err, frontier.ErrCapacity) || op != nil {
		t.Fatal("prepared a new record without capacity", op, err)
	}
	if s.sequenceNext != beforeSequence {
		t.Fatal("full-frontier deferral allocated a sequence")
	}
	if err = s.StageDiscovery(ctx, "waiting-delivery", []message.FetcherRequest{next}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DrainDiscovery(ctx, 128); err != nil || n != 0 {
		t.Fatal("full frontier acknowledged pending work", n, err)
	}
	// Existing records still accept better paths even while capacity is full.
	better := first
	better.Depth = 1
	if err = s.Admit(ctx, better); err != nil {
		t.Fatal(err)
	}
	_, current, found, err := s.lookup(ctx, first.URI)
	if err != nil || !found || current.Candidate.Request.Depth != 1 {
		t.Fatal("lost better path", current, err)
	}
	reserved, err := s.Reserve(ctx, current.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: reserved.Request, Success: true, HTTPCode: 200}); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 12; attempt++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
		_, _, found, err = s.lookup(ctx, next.URI)
		if err != nil {
			t.Fatal(err)
		}
		if found {
			break
		}
	}
	if !found || s.active.Load() != 1 {
		t.Fatal("work did not resume when capacity returned", found, s.active.Load())
	}
	if err = s.StageDiscovery(ctx, "waiting-delivery", []message.FetcherRequest{next}); err != nil {
		t.Fatal("replay", err)
	}
	if s.active.Load() != 1 {
		t.Fatal("replay consumed capacity again")
	}
}
