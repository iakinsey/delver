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

type countedWorkerEngine struct {
	Engine
	commits int
	fail    error
}

func (e *countedWorkerEngine) Commit(ctx context.Context, m []Mutation) error {
	e.commits++
	if e.fail != nil {
		return e.fail
	}
	return e.Engine.Commit(ctx, m)
}
func (e *countedWorkerEngine) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

func TestWorkerPublicationBatchDurabilityAndRejectedPrefix(t *testing.T) {
	s := workerStoreFixture(t, 1, 16, 16)
	ctx := context.Background()
	now := time.Unix(1800000000, 0)
	s.clock = func() time.Time { return now }
	var hints []frontier.Candidate
	for i := 0; i < 4; i++ {
		uri := fmt.Sprintf("https://host%d.example.test/page", i)
		if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
		_, record, _, err := s.lookup(ctx, uri)
		if err != nil {
			t.Fatal(err)
		}
		hints = append(hints, record.Candidate)
	}
	owner := s.lab.manifest.Owners[0]
	counted := &countedWorkerEngine{Engine: s.lab.shards[0].engine}
	s.lab.shards[0].engine = counted
	reserved, err := s.ReserveBatch(ctx, hints)
	if err != nil || len(reserved) != 4 || counted.commits != 1 {
		t.Fatal("reservations were not one durable batch", len(reserved), counted.commits, err)
	}
	counted.commits = 0
	if n, err := s.PublishedBatch(ctx, reserved); err != nil || n != 4 || counted.commits != 1 {
		t.Fatal("acknowledgments were not one durable batch", n, counted.commits, err)
	}
	// A fresh generation on the cooling origin must not mutate the rejected row.
	for _, r := range reserved {
		if err = s.Outcome(message.FetcherResponse{FetcherRequest: r.Request, Success: true, HTTPCode: 200}); err != nil {
			t.Fatal(err)
		}
	}
	// Use new URLs on the same origins so the original pacing is still active.
	var pending []frontier.Candidate
	for i := 0; i < 2; i++ {
		uri := fmt.Sprintf("https://host%d.example.test/next", i)
		if err = s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
		_, record, _, e := s.lookup(ctx, uri)
		if e != nil {
			t.Fatal(e)
		}
		pending = append(pending, record.Candidate)
	}
	if err = s.lab.WithOwner(owner, func(e Engine) error { return (HotCold{e}).DelayOrigin(ctx, "https://host0.example.test", 0) }); err != nil {
		t.Fatal(err)
	}
	counted.commits = 0
	prefix, err := s.ReserveBatch(ctx, pending)
	if !errors.Is(err, frontier.ErrCooling) || len(prefix) != 1 || counted.commits != 1 {
		t.Fatal("rejected batch prefix incorrect", len(prefix), counted.commits, err)
	}
	_, record, _, err := s.lookup(ctx, pending[1].Request.URI)
	if err != nil || record.Candidate.State != "pending" {
		t.Fatal("rejected suffix mutated", record.Candidate.State, err)
	}
}

func TestWorkerPublicationBatchFailedSyncDoesNotClaimCommit(t *testing.T) {
	s := workerStoreFixture(t, 1, 4, 4)
	ctx := context.Background()
	uri := "https://sync.example.test/"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	_, record, _, err := s.lookup(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected sync failure")
	s.lab.shards[0].engine = &countedWorkerEngine{Engine: s.lab.shards[0].engine, fail: injected}
	out, err := s.ReserveBatch(ctx, []frontier.Candidate{record.Candidate})
	if !errors.Is(err, injected) || len(out) != 0 || !errors.Is(s.HealthError(), injected) {
		t.Fatal("failed sync acknowledged or not fenced", out, err, s.HealthError())
	}
	if s.Health() == "" {
		t.Fatal("runtime health hid the sticky storage failure")
	}
	_, record, _, err = s.lookup(ctx, uri)
	if err != nil || record.Candidate.State != "pending" {
		t.Fatal("failed sync changed visible state", record.Candidate.State, err)
	}
}
