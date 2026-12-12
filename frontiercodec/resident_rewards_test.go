package frontiercodec

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

// Scheduling must remain possible without ANY reads of the storage engine.
type residentRewardReadFailure struct{ Engine }

func (e residentRewardReadFailure) Get(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("unexpected scheduling database read")
}
func (e residentRewardReadFailure) ReadView(context.Context) (ReadView, error) {
	return nil, errors.New("unexpected scheduling database snapshot")
}
func TestResidentScoresReadOnlyActiveOwnerMemory(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200, ContentMD5: "reward", ElapsedTimeMs: 10, Header: map[string][]string{"Content-Type": {"text/html"}}}); err != nil {
		t.Fatal(err)
	}
	// sub.a.test remains active, retaining a.test's updated site reward.
	var originals []Engine
	for _, physical := range s.lab.shards {
		physical.mu.Lock()
		originals = append(originals, physical.engine)
		physical.engine = residentRewardReadFailure{physical.engine}
		physical.mu.Unlock()
	}
	defer func() {
		for i, physical := range s.lab.shards {
			physical.mu.Lock()
			physical.engine = originals[i]
			physical.mu.Unlock()
		}
	}()
	got, err := s.Scores(hints)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(got["sub.a.test"]-.02) > 1e-15 || got["b.test"] != 0 {
		t.Fatal(got)
	}
	page, err := s.ScanOriginPublicationCandidates(ctx, "adaptive", "", frontier.ScanCursor{}, 128, 128,
		func(message.FetcherRequest) (bool, error) {
			t.Fatal("loaded work without origin admission")
			return false, nil
		},
		func(string) (int, error) { return 0, nil })
	if err != nil || len(page.Candidates) != 0 {
		t.Fatalf("busy origin required payload IO: %v %v", page, err)
	}
	// Runnable order is resident even when payload storage is unavailable.
	// Full candidate materialization is a separate stable-ID point read.
	var selected int
	for _, actor := range s.actors {
		heads, err := actor.Select(ctx, "h", 0, 128, 99, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		selected += len(heads)
	}
	if selected != 3 {
		t.Fatalf("resident heads=%d", selected)
	}
	if _, err := s.Candidates(ctx, "adaptive", "", 128); err == nil {
		t.Fatal("materialization ignored unavailable payload storage")
	}
}
