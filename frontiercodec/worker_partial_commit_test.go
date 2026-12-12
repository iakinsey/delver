package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

type coordinatedCommitEngine struct {
	Engine
	signal  chan struct{}
	once    sync.Once
	failure error
	wait    bool
}

func (e *coordinatedCommitEngine) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *coordinatedCommitEngine) Commit(ctx context.Context, m []Mutation) error {
	if e.wait {
		select {
		case <-e.signal:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return errors.New("independent shard did not commit")
		}
		return e.failure
	}
	if err := e.Engine.Commit(ctx, m); err != nil {
		return err
	}
	e.once.Do(func() { close(e.signal) })
	return nil
}

func TestNativePublicationPartialShardCommitRecoversUnreturnedReservations(t *testing.T) {
	s := workerStoreFixture(t, 4, 8, 8)
	ctx := context.Background()
	var records []CandidateRecord
	owner0 := -1
	for i := 0; len(records) < 2; i++ {
		uri := fmt.Sprintf("https://partial%d.test/page", i)
		owner, err := s.lab.routeCapturedSite(site.Key(uri))
		if err != nil {
			t.Fatal(err)
		}
		if len(records) > 0 && owner.Shard == owner0 {
			continue
		}
		if err = s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
		_, record, _, err := s.lookup(ctx, uri)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
		if owner0 < 0 {
			owner0 = owner.Shard
		}
	}
	failedOwner, _ := s.lab.routeCapturedSite(site.Key(records[0].Candidate.Request.URI))
	otherOwner, _ := s.lab.routeCapturedSite(site.Key(records[1].Candidate.Request.URI))
	gate := make(chan struct{})
	injected := errors.New("injected first-shard sync failure after independent commit")
	s.lab.shards[failedOwner.Shard].engine = &coordinatedCommitEngine{Engine: s.lab.shards[failedOwner.Shard].engine, signal: gate, wait: true, failure: injected}
	s.lab.shards[otherOwner.Shard].engine = &coordinatedCommitEngine{Engine: s.lab.shards[otherOwner.Shard].engine, signal: gate}
	out, err := s.ReserveBatch(ctx, []frontier.Candidate{records[0].Candidate, records[1].Candidate})
	if !errors.Is(err, injected) || len(out) != 0 {
		t.Fatal("partial batch claimed an uncommitted prefix", out, err)
	}
	_, later, found, err := s.lookup(ctx, records[1].Candidate.Request.URI)
	if err != nil || !found || later.Candidate.State != "reserved" {
		t.Fatal("independent durable reservation lost", later, found, err)
	}
	root := s.lab.root
	if err = s.lab.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	recovered, err := NewWorkerStore(ctx, reopened, s.params, s.policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := recovered.Candidates(ctx, "breadth_first", "", 128)
	if err != nil || len(candidates) != 2 {
		t.Fatal("recovery omitted unreturned reservation", candidates, err)
	}
	reserved, err := recovered.ReserveBatch(ctx, candidates)
	if err != nil || len(reserved) != 2 {
		t.Fatal(reserved, err)
	}
	if n, err := recovered.PublishedBatch(ctx, reserved); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	for _, c := range reserved {
		if err = recovered.Outcome(message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200}); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := recovered.Counts()
	if err != nil || counts["pending_and_active"] != 0 || counts["reserved"] != 0 {
		t.Fatal("recovered batch leaked work", counts, err)
	}
}
