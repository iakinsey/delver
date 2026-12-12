package frontiercodec

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/iakinsey/delver/types/message"
)

func knownDiscoveryFixture(t *testing.T) *WorkerStore {
	t.Helper()
	s := preparedEvidenceFixture(t)
	ctx := context.Background()
	t.Cleanup(func() { s.evidence.Close() })
	s.lab.workerStarted.Store(false)
	if err := s.lab.RebuildHostRouting(ctx, s.evidence.EvidenceConfiguration(), s.policy, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.lab.EnableConcurrentEvidence(); err != nil {
		t.Fatal(err)
	}
	if err := s.lab.EnableKnownDiscoveryCompletion(); err != nil {
		t.Fatal(err)
	}
	var err error
	s.detector, err = NewDetector(s.lab, s.evidence.EvidenceConfiguration(), s.policy)
	if err != nil {
		t.Fatal(err)
	}
	s.lab.workerStarted.Store(true)
	return s
}

func TestKnownDiscoveryCompletionPreservesMixedReceiptsAndBetterPaths(t *testing.T) {
	s := knownDiscoveryFixture(t)
	ctx := context.Background()
	known := message.FetcherRequest{URI: "https://known.test/", Origin: "https://source.test/", Depth: 4}
	fresh := message.FetcherRequest{URI: "https://fresh.test/", Origin: known.Origin, Depth: 4}
	if err := s.Admit(ctx, known); err != nil {
		t.Fatal(err)
	}
	input := []message.FetcherRequest{known, fresh, known}
	if err := s.StageDiscovery(ctx, "mixed-known", input); err != nil {
		t.Fatal(err)
	}
	if ref, err := s.reference(ctx, known.Origin); err != nil || ref.ID == 0 {
		t.Fatal("source identity was omitted", ref, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 1 || counts["pending_and_active"] != 1 {
		t.Fatal(counts, err)
	}
	if err = s.StageDiscovery(ctx, "mixed-known", input); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	counts, err = s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["pending_and_active"] != 2 {
		t.Fatal(counts, err)
	}
	_, before, _, err := s.lookup(ctx, known.URI)
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]message.FetcherRequest(nil), input...)
	changed[0].Depth = 1
	if err = s.StageDiscovery(ctx, "mixed-known", changed); err == nil {
		t.Fatal("changed replay accepted")
	}
	_, after, _, err := s.lookup(ctx, known.URI)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("rejected replay had effects", err)
	}
	if err = s.StageDiscovery(ctx, "better-known", changed[:1]); err != nil {
		t.Fatal(err)
	}
	_, after, _, err = s.lookup(ctx, known.URI)
	if err != nil || after.Candidate.Request.Depth != 4 {
		t.Fatal("better path bypassed staging", after, err)
	}
	for i := 0; i < 5; i++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, after, _, err = s.lookup(ctx, known.URI)
	if err != nil || after.ID != before.ID || after.Candidate.Sequence != before.Candidate.Sequence || after.Candidate.Request.Depth != 1 {
		t.Fatal("better path or identity lost", after, err)
	}
}

func TestKnownDiscoveryCompletionConcurrentReplayAndFullFrontier(t *testing.T) {
	s := knownDiscoveryFixture(t)
	ctx := context.Background()
	s.params.MaxPending = 1
	known := message.FetcherRequest{URI: "https://known.test/", Origin: "https://source.test/"}
	fresh := message.FetcherRequest{URI: "https://fresh.test/", Origin: known.Origin}
	if err := s.Admit(ctx, known); err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			failures <- s.StageDiscovery(ctx, "concurrent-known", []message.FetcherRequest{known, fresh})
		}()
	}
	wait.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 1 || counts["pending_and_active"] != 1 {
		t.Fatal(counts, err)
	}
	if _, err = s.DrainDiscovery(ctx, 128); err != nil {
		t.Fatal(err)
	}
	counts, err = s.Counts()
	if err != nil || counts["deferred_discoveries"] != 1 || counts["pending_and_active"] != 1 {
		t.Fatal("capacity or pending work lost", counts, err)
	}
}

func TestKnownDiscoveryCompletionInterruptedBeforeReceipt(t *testing.T) {
	s := knownDiscoveryFixture(t)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://known.test/", Origin: "https://source.test/"}
	if err := s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
	target, err := s.reference(ctx, r.URI)
	if err != nil {
		t.Fatal(err)
	}
	source, err := s.reference(ctx, r.Origin)
	if err != nil {
		t.Fatal(err)
	}
	// Ensure the injected failure is after known admission, rather than the
	// preliminary source-identity write fence.
	resolved, err := s.lab.InternReferences(ctx, []IdentityRef{source})
	if err != nil {
		t.Fatal(err)
	}
	source = resolved[0]
	events := []StagedEvent{{Position: 0, Target: target, Source: source, Request: r}}
	hash := sha256.Sum256([]byte("synthetic original input"))
	fail := func([]message.FetcherRequest, func() error) error { return context.Canceled }
	if err = s.finishKnownDiscoveryChunk(ctx, "interrupted", "source.test", events, []bool{true}, fail, &hash); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	pass := func(rows []message.FetcherRequest, commit func() error) error {
		var refs []string
		for _, r := range rows {
			refs = append(refs, r.URI, r.Origin, r.ScopeRoot)
		}
		return s.policy.GuardMany(refs, commit)
	}
	if err = s.finishKnownDiscoveryChunk(ctx, "interrupted", "source.test", events, []bool{true}, pass, &hash); err != nil {
		t.Fatal(err)
	}
	if err = s.finishKnownDiscoveryChunk(ctx, "interrupted", "source.test", events, []bool{true}, pass, &hash); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["pending_and_active"] != 1 {
		t.Fatal("interrupted completion lost work or duplicated state", counts, err)
	}
	wrong := sha256.Sum256([]byte("changed input"))
	if err = s.finishKnownDiscoveryChunk(ctx, "interrupted", "source.test", events, []bool{true}, pass, &wrong); err == nil {
		t.Fatal("empty receipt accepted changed input")
	}
}

func TestKnownDiscoveryCompletionRetainsRedirectSourceAndScopeIdentities(t *testing.T) {
	s := knownDiscoveryFixture(t)
	ctx := context.Background()
	seed := message.FetcherRequest{URI: "https://known.test/"}
	if err := s.Admit(ctx, seed); err != nil {
		t.Fatal(err)
	}
	r := seed
	r.Origin = "https://redirected-source.test/page"
	r.ScopeRoot = "https://scope.test/"
	r.Depth = 1
	for _, uri := range []string{r.Origin, r.ScopeRoot} {
		if ref, err := s.reference(ctx, uri); err != nil || ref.ID != 0 {
			t.Fatal("fixture identity already exists", ref, err)
		}
	}
	if err := s.StageDiscovery(ctx, "known-with-new-references", []message.FetcherRequest{r}); err != nil {
		t.Fatal(err)
	}
	for _, uri := range []string{r.Origin, r.ScopeRoot} {
		if ref, err := s.reference(ctx, uri); err != nil || ref.ID <= 0 {
			t.Fatal("reference omitted", ref, err)
		}
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["pending_and_active"] != 1 {
		t.Fatal(counts, err)
	}
}

func TestKnownDiscoveryCompletionBlockedAndReferenceOnlyTargets(t *testing.T) {
	s := knownDiscoveryFixture(t)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://blocked.test/", Origin: "https://source.test/"}
	if err := s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.policy.Trigger(r.URI, "synthetic", "crawl", "run", 0); err == nil {
		t.Fatal("missing block")
	}
	if err := s.StageDiscovery(ctx, "blocked-known", []message.FetcherRequest{r}); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 {
		t.Fatal(counts, err)
	}
	fresh := message.FetcherRequest{URI: "https://fresh.test/", Origin: "https://source.test/"}
	if err = s.StageDiscovery(ctx, "reference-first", []message.FetcherRequest{fresh}); err != nil {
		t.Fatal(err)
	}
	if err = s.StageDiscovery(ctx, "reference-second", []message.FetcherRequest{fresh}); err != nil {
		t.Fatal(err)
	}
	counts, err = s.Counts()
	if err != nil || counts["deferred_discoveries"] != 2 {
		t.Fatal("reference identity mistaken for admitted URL", counts, err)
	}
}
