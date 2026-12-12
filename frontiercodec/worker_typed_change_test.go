package frontiercodec

import (
	"context"
	"reflect"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

func TestTypedMutationKeepsNoOpDurabilityAndInPlaceProvenance(t *testing.T) {
	s := workerStoreFixture(t, 1, 8, 8)
	ctx := context.Background()
	uri := "https://synthetic.test/provenance"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	set := func(values []int64) error {
		_, err := s.mutate(ctx, uri, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
			current.Candidate.Origins = values
			return current, nil
		})
		return err
	}
	if err := set([]int64{1<<54 + 3, 1<<54 + 7}); err != nil {
		t.Fatal(err)
	}
	count := &countedWorkerEngine{Engine: s.lab.shards[0].engine}
	s.lab.shards[0].engine = count
	_, err := s.mutate(ctx, uri, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
		return current, nil
	})
	if err != nil || count.commits != 0 {
		t.Fatal("no-op introduced durable write", count.commits, err)
	}
	_, err = s.mutate(ctx, uri, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
		current.Candidate.Origins[0]++
		return current, nil
	})
	if err != nil || count.commits != 1 {
		t.Fatal("in-place provenance mutation was not committed", count.commits, err)
	}
	_, record, exists, err := s.lookup(ctx, uri)
	if err != nil || !exists || !reflect.DeepEqual(record.Candidate.Origins, []int64{1<<54 + 4, 1<<54 + 7}) {
		t.Fatal("provenance lost", record, err)
	}
}
