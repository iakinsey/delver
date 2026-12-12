package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// RebindReplayDelivery is for isolated clone recovery after the unchanged
// durable queue Recover method assigns a replacement request identity. It must
// never be used to reset a production delivery or restore a stale snapshot.
func (s *WorkerStore) RebindReplayDelivery(ctx context.Context, uri string, expected, generation, replacement types.UUID) error {
	if expected == "" || generation == "" || replacement == "" {
		return errors.New("complete replay delivery identity required")
	}
	_, err := s.mutate(ctx, uri, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
		if current == nil {
			return nil, errors.New("captured delivery missing native primary")
		}
		c := current.Candidate
		if c.State != "dispatched" || c.Terminal != 0 || c.Request.FrontierGeneration != generation || (c.Request.RequestID != expected && c.Request.RequestID != replacement) {
			return nil, errors.New("replay delivery identity changed")
		}
		c.Request.RequestID = replacement
		return &CandidateRecord{ID: current.ID, Candidate: c}, nil
	})
	return err
}

func (s *WorkerStore) ReplayStoragePath() string { return s.lab.root }
func (s *WorkerStore) DispatchedRequest(uri string) (message.FetcherRequest, bool, error) {
	if err := s.HealthError(); err != nil {
		return message.FetcherRequest{}, false, err
	}
	uri, err := frontiermodel.Normalize(uri, "")
	if err != nil {
		return message.FetcherRequest{}, false, err
	}
	owner, err := s.lab.routeCapturedSite(site.Key(uri))
	if err != nil {
		return message.FetcherRequest{}, false, err
	}
	var result message.FetcherRequest
	found := false
	err = s.lab.WithReadView(context.Background(), owner, func(r Reader) error {
		raw, err := r.Get(context.Background(), dispatchedIndexKey(uri))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var ids []int64
		if err = json.Unmarshal(raw, &ids); err != nil {
			return err
		}
		for _, id := range ids {
			row, err := LoadPending(context.Background(), r, id)
			if err != nil {
				return err
			}
			if row.URI != uri {
				continue
			}
			record, err := CandidateFromPending(row)
			if err != nil {
				return err
			}
			if !isDispatched(&record) {
				return errors.New("stale dispatched directory entry")
			}
			result, found = record.Candidate.Request, true
			return nil
		}
		return nil
	})
	return result, found, err
}
