package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

type cancelResetEngine struct {
	Engine
	cancel  context.CancelFunc
	commits int
}

func (e *cancelResetEngine) Commit(ctx context.Context, rows []Mutation) error {
	if err := e.Engine.Commit(ctx, rows); err != nil {
		return err
	}
	e.commits++
	if e.commits == 2 {
		e.cancel()
	}
	return nil
}
func (e *cancelResetEngine) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}

func TestRecoveryIndexUpgradeResumesAndPreservesPrimaryState(t *testing.T) {
	s := workerStoreFixture(t, 1, 8, 8)
	ctx := context.Background()
	uri := "https://repair.example.test/path"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	_, before, _, err := s.lookup(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	owner := s.owners()[0]
	old := s.lab.shards[0].engine
	counts, err := readNativeCounts(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	counts.Version = 4
	raw, _ := json.Marshal(counts)
	if err = old.Commit(ctx, []Mutation{{Record: Record{[]byte("native/counts"), raw}}, {Record: Record{[]byte("native/outcome/preserved"), []byte("receipt")}}}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	s.lab.shards[0].engine = &cancelResetEngine{Engine: old, cancel: cancel}
	if err = s.lab.ResetLegacyRecoveryIndexes(cancelled, owner); !errors.Is(err, context.Canceled) {
		t.Fatal("reset did not checkpoint interruption", err)
	}
	if _, err = s.lab.NativeCountSnapshot(ctx); err == nil {
		t.Fatal("incomplete reset appeared ready")
	}
	s.lab.shards[0].engine = old
	if err = s.lab.ResetLegacyRecoveryIndexes(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err = s.lab.RebuildNativeCounts(ctx, owner, nil); err != nil {
		t.Fatal(err)
	}
	_, after, _, err := s.lookup(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := CandidateDigest(before)
	b, _ := CandidateDigest(after)
	if a != b {
		t.Fatal("derived repair changed primary state")
	}
	if raw, err = old.Get(ctx, []byte("native/outcome/preserved")); err != nil || string(raw) != "receipt" {
		t.Fatal("repair removed unrelated receipt", err)
	}
	heads, err := old.Scan(ctx, []byte("native/active/"), nil, 128)
	if err != nil || len(heads) != 1 {
		t.Fatal(len(heads), err)
	}
	var head Head
	if err = json.Unmarshal(heads[0].Value, &head); err != nil || head.Site != site.Key(uri) || head.Origin != "https://repair.example.test" {
		t.Fatal(head, err)
	}
}
