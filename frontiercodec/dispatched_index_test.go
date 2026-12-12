package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

type noColdReadEngine struct{ Engine }
type noColdReadView struct{ ReadView }

func (e *noColdReadEngine) ReadView(ctx context.Context) (ReadView, error) {
	r, err := e.Engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return &noColdReadView{r}, nil
}
func (r *noColdReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	for _, prefix := range []string{"url/", "state/", "exact/"} {
		if bytes.HasPrefix(key, []byte(prefix)) {
			return nil, errors.New("completed-history check read cold frontier state")
		}
	}
	return r.ReadView.Get(ctx, key)
}

func TestDispatchedLookupSkipsRetainedHistory(t *testing.T) {
	s := workerStoreFixture(t, 1, 8, 8)
	ctx := context.Background()
	uri := "https://completed.example.test/"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	_, record, _, _ := s.lookup(ctx, uri)
	reservation, err := s.Reserve(ctx, record.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Published(reservation); err != nil {
		t.Fatal(err)
	}
	if request, found, err := s.DispatchedRequest(uri); err != nil || !found || request.RequestID != reservation.Request.RequestID {
		t.Fatal(found, err)
	}
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: reservation.Request, Success: true, HTTPCode: 200}); err != nil {
		t.Fatal(err)
	}
	old := s.lab.shards[0].engine
	s.lab.shards[0].engine = &noColdReadEngine{old}
	defer func() { s.lab.shards[0].engine = old }()
	for _, uri := range []string{uri, "https://unknown.other.test/"} {
		if _, found, err := s.DispatchedRequest(uri); err != nil || found {
			t.Fatal("negative lookup touched retained primary", found, err)
		}
	}
}

func TestDispatchedDirectoryVerifiesCollisionIdentities(t *testing.T) {
	s := workerStoreFixture(t, 1, 8, 8)
	ctx := context.Background()
	var records []CandidateRecord
	for _, uri := range []string{"https://first.example.test/", "https://other.example.test/"} {
		if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
		_, record, _, _ := s.lookup(ctx, uri)
		r, err := s.Reserve(ctx, record.Candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Published(r); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	// Force an additional, different full identity into the selected hash bucket.
	raw, _ := json.Marshal([]int64{records[1].ID, records[0].ID})
	if err := s.lab.shards[0].engine.Commit(ctx, []Mutation{{Record: Record{dispatchedIndexKey(records[0].Candidate.Request.URI), raw}}}); err != nil {
		t.Fatal(err)
	}
	got, found, err := s.DispatchedRequest(records[0].Candidate.Request.URI)
	if err != nil || !found || got.URI != records[0].Candidate.Request.URI {
		t.Fatal("hash was trusted without full URI verification", got, found, err)
	}
}

func TestCapturedDispatchedBackfillRejectsMissingInventory(t *testing.T) {
	s := workerStoreFixture(t, 1, 8, 8)
	ctx := context.Background()
	uri := "https://inventory.example.test/"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	_, record, _, _ := s.lookup(ctx, uri)
	r, err := s.Reserve(ctx, record.Candidate)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Published(r); err != nil {
		t.Fatal(err)
	}
	if err = s.lab.PrepareCapturedDispatchedIndex(ctx, nil); err == nil {
		t.Fatal("incomplete inventory accepted")
	}
	if err = s.lab.shards[0].engine.Commit(ctx, []Mutation{{Record: Record{Key: []byte(dispatchedReadyKey)}, Delete: true}, {Record: Record{Key: dispatchedIndexKey(uri)}, Delete: true}}); err != nil {
		t.Fatal(err)
	}
	if err = s.lab.PrepareCapturedDispatchedIndex(ctx, []message.FetcherRequest{r.Request}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.DispatchedRequest(uri); err != nil || !found {
		t.Fatal(found, err)
	}
}
