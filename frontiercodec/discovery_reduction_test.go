package frontiercodec

import (
	"context"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/types/message"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func reductionFixture(t *testing.T) *WorkerStore {
	t.Helper()
	s := preparedEvidenceFixture(t)
	t.Cleanup(func() { s.evidence.Close() })
	return s
}
func TestStateNeutralDiscoveryMatchesExistingAdmission(t *testing.T) {
	for _, state := range []string{"pending", "reserved", "dispatched", "retry_wait", "completed", "dedup", "failed", "excluded"} {
		for _, depth := range []int{1, 4, 8} {
			t.Run(state+string(rune('0'+depth)), func(t *testing.T) {
				s := reductionFixture(t)
				ctx := context.Background()
				r := message.FetcherRequest{URI: "https://target.test/", Depth: 4}
				if err := s.Admit(ctx, r); err != nil {
					t.Fatal(err)
				}
				_, before, _, err := s.lookup(ctx, r.URI)
				if err != nil {
					t.Fatal(err)
				}
				_, err = s.mutate(ctx, r.URI, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
					current.Candidate.State = state
					if state == "completed" || state == "dedup" || state == "failed" {
						current.Candidate.Terminal = 1
					}
					return current, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				_, before, _, err = s.lookup(ctx, r.URI)
				if err != nil {
					t.Fatal(err)
				}
				c := before.Candidate
				incoming := message.FetcherRequest{URI: r.URI, Origin: "https://new-source.test/", Depth: depth}
				neutral := frontiermodel.StateNeutralDiscovery(c, incoming, s.exclusionPolicy())
				if neutral && (!c.NormalPinned || !frontiermodel.CoalescibleDiscovery(c, incoming, s.exclusionPolicy())) {
					t.Fatal("unsafe neutral decision")
				}
				if !neutral {
					return
				}
				// The retained candidate itself is the durable unchanged effect. Verify
				// the real admission reducer makes precisely that same unchanged result.
				if err = s.Admit(ctx, incoming); err != nil {
					t.Fatal(err)
				}
				_, after, _, err := s.lookup(ctx, r.URI)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("neutral reducer changed state", before, after, err)
				}
			})
		}
	}
}
func TestNeutralDiscoveryDrainsLegacyChunksWithoutReadmitting(t *testing.T) {
	s := reductionFixture(t)
	ctx := context.Background()
	uri := "https://retained.test/page"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 2}); err != nil {
		t.Fatal(err)
	}
	_, before, _, err := s.lookup(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	requests := []message.FetcherRequest{{URI: uri, Depth: 3, Origin: "https://legacy-source.test/"}, {URI: uri, Depth: 1, Origin: "https://legacy-source.test/"}}
	var events []StagedEvent
	for i, r := range requests {
		target, err := s.reference(ctx, r.URI)
		if err != nil {
			t.Fatal(err)
		}
		source, err := s.reference(ctx, r.Origin)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, StagedEvent{Position: uint8(i), Target: target, Source: source, Request: r})
	}
	fence := func(rows []message.FetcherRequest, commit func() error) error {
		var refs []string
		for _, r := range rows {
			refs = append(refs, r.URI, r.Origin, r.ScopeRoot)
		}
		return s.policy.GuardMany(refs, commit)
	}
	if _, err = s.lab.StageChunk(ctx, "legacy-neutral-and-better", "legacy-source.test", events, fence); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, after, found, err := s.lookup(ctx, uri)
	if err != nil || !found || before.ID != after.ID || before.Candidate.Sequence != after.Candidate.Sequence || after.Candidate.Request.Depth != 1 {
		t.Fatal("legacy better path lost", after, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 {
		t.Fatal(counts, err)
	}
}

type stagedDrainFailure struct {
	Engine
	after bool
	fired *atomic.Bool
}

func (e *stagedDrainFailure) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func (e *stagedDrainFailure) Commit(ctx context.Context, rows []Mutation) error {
	for _, row := range rows {
		if strings.HasPrefix(string(row.Key), "stage/ack-receipt/") && e.fired.CompareAndSwap(false, true) {
			if e.after {
				if err := e.Engine.Commit(ctx, rows); err != nil {
					return err
				}
			}
			return errors.New("synthetic staged acknowledgment failure")
		}
	}
	return e.Engine.Commit(ctx, rows)
}
func TestNeutralStagedDrainRecoversUncertainAcknowledgment(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/after=%v", shards, after), func(t *testing.T) {
				ctx := context.Background()
				s := workerStoreFixture(t, shards, 8, 8)
				uri := "https://retained.test/page"
				if err := s.Admit(ctx, message.FetcherRequest{URI: uri, Depth: 2}); err != nil {
					t.Fatal(err)
				}
				if _, err := s.mutate(ctx, uri, func(_ Owner, _ *bufferedEngine, current *CandidateRecord, _ int64) (*CandidateRecord, error) {
					current.Candidate.NormalPinned = true
					return current, nil
				}); err != nil {
					t.Fatal(err)
				}
				input := []message.FetcherRequest{{URI: uri, Depth: 3, Origin: "https://source.test/"}}
				target, e := s.reference(ctx, input[0].URI)
				if e != nil {
					t.Fatal(e)
				}
				source, e := s.reference(ctx, input[0].Origin)
				if e != nil {
					t.Fatal(e)
				}
				fence := func(rows []message.FetcherRequest, commit func() error) error {
					var refs []string
					for _, r := range rows {
						refs = append(refs, r.URI, r.Origin, r.ScopeRoot)
					}
					return s.policy.GuardMany(refs, commit)
				}
				if _, e = s.lab.StageChunk(ctx, "old-staging", "source.test", []StagedEvent{{Position: 0, Target: target, Source: source, Request: input[0]}}, fence); e != nil {
					t.Fatal(e)
				}
				_, before, _, err := s.lookup(ctx, uri)
				if err != nil {
					t.Fatal(err)
				}
				fired := &atomic.Bool{}
				for _, shard := range s.lab.shards {
					shard.engine = &stagedDrainFailure{Engine: shard.engine, after: after, fired: fired}
				}
				if _, err = s.DrainDiscovery(ctx, 128); err == nil || !fired.Load() {
					t.Fatal("ack failure was hidden", err)
				}
				root := s.lab.root
				if err = s.lab.Close(); err != nil {
					t.Fatal(err)
				}
				lab, err := Open(root)
				if err != nil {
					t.Fatal(err)
				}
				defer lab.Close()
				restored, err := NewWorkerStore(ctx, lab, s.params, s.policy, nil)
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 8; i++ {
					if _, err = restored.DrainDiscovery(ctx, 128); err != nil {
						t.Fatal(err)
					}
				}
				_, got, found, err := restored.lookup(ctx, uri)
				if err != nil || !found || !reflect.DeepEqual(before, got) {
					t.Fatal("neutral state changed", err)
				}
				counts, err := restored.Counts()
				if err != nil || counts["deferred_discoveries"] != 0 {
					t.Fatal(counts, err)
				}
			})
		}
	}
}
