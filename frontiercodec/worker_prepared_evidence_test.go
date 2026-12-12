package frontiercodec

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
)

func preparedEvidenceFixture(t *testing.T) *WorkerStore {
	t.Helper()
	s := workerStoreFixture(t, 4, 32, 32)
	settings := repetition.Default()
	evidence, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	evidence.SetProtection(s.policy)
	evidence.EnableEvidenceOwner()
	s.evidence = evidence
	return s
}
func changePreparedEvidence(ctx context.Context, s *WorkerStore, id string) error {
	return s.evidence.RecordOutcomeMetadata(ctx, id, message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "https://unrelated.test/"}, Success: true, HTTPCode: 200}, "unrelated.test")
}
func TestPreparedAdmissionRejectsChangedURLState(t *testing.T) {
	s := preparedEvidenceFixture(t)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/", Depth: 5}
	op, err := s.prepareAdmission(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.prepareAdmissionEvidence(ctx, []*admissionOperation{op}); err != nil {
		t.Fatal(err)
	}
	better := r
	better.Depth = 1
	if err = s.Admit(ctx, better); err != nil {
		t.Fatal(err)
	}
	_, err = s.mutate(ctx, r.URI, s.admissionMutation(ctx, op), func() error { return checkAdmissionEvidence(op) })
	if !errors.Is(err, errPreparedEvidenceChanged) {
		t.Fatal("stale native state was accepted", err)
	}
	_, record, found, err := s.lookup(ctx, r.URI)
	if err != nil || !found || record.Candidate.Request.Depth != 1 {
		t.Fatal("better path changed", record, found, err)
	}
	if s.active.Load() != 1 || s.HealthError() != nil {
		t.Fatal("stale preparation leaked a ticket or poisoned storage", s.active.Load(), s.HealthError())
	}
}
func TestPreparedAdmissionRechecksEvidenceAtFinalWriteFence(t *testing.T) {
	s := preparedEvidenceFixture(t)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}
	op, err := s.prepareAdmission(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.prepareAdmissionEvidence(ctx, []*admissionOperation{op}); err != nil {
		t.Fatal(err)
	}
	_, err = s.mutate(ctx, r.URI, s.admissionMutation(ctx, op), func() error {
		if err := changePreparedEvidence(ctx, s, "late-revision"); err != nil {
			return err
		}
		return checkAdmissionEvidence(op)
	})
	s.finishAdmission(op, false)
	if !errors.Is(err, errPreparedEvidenceChanged) {
		t.Fatal("late evidence was accepted", err)
	}
	_, _, found, err := s.lookup(ctx, r.URI)
	if err != nil || found || s.active.Load() != 0 || s.HealthError() != nil {
		t.Fatal("failed preparation committed or leaked state", found, err, s.active.Load(), s.HealthError())
	}
	if err = s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
}

type evidenceInvalidatingEngine struct {
	Engine
	once       sync.Once
	invalidate func() error
	err        error
}

func (e *evidenceInvalidatingEngine) Get(ctx context.Context, key []byte) ([]byte, error) {
	e.once.Do(func() { e.err = e.invalidate() })
	if e.err != nil {
		return nil, e.err
	}
	return e.Engine.Get(ctx, key)
}
func (e *evidenceInvalidatingEngine) ReadView(ctx context.Context) (ReadView, error) {
	return e.Engine.(Snapshotter).ReadView(ctx)
}
func TestUnrelatedEvidenceWritesDoNotDeferOrdinaryAdmission(t *testing.T) {
	s := preparedEvidenceFixture(t)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}
	if err := s.StageDiscovery(ctx, "kept-delivery", []message.FetcherRequest{r}); err != nil {
		t.Fatal(err)
	}
	owner, err := s.lab.routeCapturedSite("target.test")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.lab.WithOwner(owner, func(e Engine) error {
		s.lab.shards[owner.Shard].engine = &evidenceInvalidatingEngine{Engine: e, invalidate: func() error { return changePreparedEvidence(ctx, s, "during-admission") }}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	n, err := s.DrainDiscovery(ctx, 128)
	if err != nil || n != 1 {
		t.Fatal("unrelated metadata write deferred ordinary admission", n, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || s.active.Load() != 1 || s.HealthError() != nil {
		t.Fatal("receipt or active state changed", counts, err, s.HealthError())
	}
	if err = s.StageDiscovery(ctx, "kept-delivery", []message.FetcherRequest{r}); err != nil {
		t.Fatal("replay", err)
	}
	if s.active.Load() != 1 {
		t.Fatal("replay consumed another slot")
	}

}

func TestPreparedNoopAdmissionStillValidatesEvidence(t *testing.T) {
	s := preparedEvidenceFixture(t)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://target.test/", Origin: "https://source.test/"}
	if err := s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
	op, err := s.prepareAdmission(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.prepareAdmissionEvidence(ctx, []*admissionOperation{op}); err != nil {
		t.Fatal(err)
	}
	_, err = s.mutate(ctx, r.URI, s.admissionMutation(ctx, op), func() error {
		if err := changePreparedEvidence(ctx, s, "noop-late-revision"); err != nil {
			return err
		}
		return checkAdmissionEvidence(op)
	})
	s.finishAdmission(op, false)
	if !errors.Is(err, errPreparedEvidenceChanged) {
		t.Fatal("no-op acknowledged stale classification", err)
	}
	if s.active.Load() != 1 || s.HealthError() != nil {
		t.Fatal("no-op changed active state or health", s.active.Load(), s.HealthError())
	}
}
