package frontiercodec

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
	"testing"
)

func TestMixedStagingPreservesReceiptsAndPendingWork(t *testing.T) {
	s := workerStoreFixture(t, 4, 32, 32)
	ctx := context.Background()
	known := message.FetcherRequest{URI: "https://known.test/", Origin: "https://source.test/"}
	fresh := message.FetcherRequest{URI: "https://fresh.test/", Origin: known.Origin}
	if err := s.Admit(ctx, known); err != nil {
		t.Fatal(err)
	}
	if err := s.StageDiscovery(ctx, "mixed", []message.FetcherRequest{known, fresh, known}); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 3 {
		t.Fatal(counts, err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, _, found, err := s.lookup(ctx, fresh.URI)
	if !found || err != nil {
		t.Fatal(found, err)
	}
	if err := s.StageDiscovery(ctx, "mixed", []message.FetcherRequest{known, fresh, known}); err != nil {
		t.Fatal(err)
	}
	counts, err = s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["pending_and_active"] != 2 {
		t.Fatal(counts, err)
	}
}

func TestStagedSeedRetainsNormalProvenance(t *testing.T) {
	s := workerStoreFixture(t, 4, 1, 1)
	ctx := context.Background()
	settings := repetition.Default()
	evidence, err := frontier.OpenStore(frontier.StoreParams{Path: t.TempDir(), RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	defer evidence.Close()
	evidence.SetProtection(s.policy)
	evidence.EnableEvidenceOwner()
	s.evidence = evidence
	r := message.FetcherRequest{URI: "https://target.test/page", Origin: "https://source.test/", Depth: 1}
	if err = s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
	r.Origin = ""
	if err = s.StageDiscovery(ctx, "normal-seed", []message.FetcherRequest{r}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, c, found, err := s.lookup(ctx, r.URI)
	if err != nil || !found || !c.Candidate.NormalPinned || c.Candidate.Repeated {
		t.Fatal("normal provenance lost", c, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["pending_and_active"] != 1 {
		t.Fatal(counts, err)
	}
}

func TestFilteredEmptyChunkStillRejectsChangedReplay(t *testing.T) {
	s := workerStoreFixture(t, 4, 32, 32)
	ctx := context.Background()
	blocked := message.FetcherRequest{URI: "https://blocked.test/page", Origin: "https://source.test/"}
	if _, err := s.policy.Trigger(blocked.URI, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err := s.StageDiscovery(ctx, "empty", []message.FetcherRequest{blocked}); err != nil {
		t.Fatal(err)
	}
	if err := s.StageDiscovery(ctx, "empty", []message.FetcherRequest{blocked}); err != nil {
		t.Fatal(err)
	}
	changed := blocked
	changed.URI = "https://unrelated.test/page"
	if err := s.StageDiscovery(ctx, "empty", []message.FetcherRequest{changed}); err == nil {
		t.Fatal("empty filtered receipt forgot original input")
	}
	_, _, found, err := s.lookup(ctx, changed.URI)
	if found || err != nil {
		t.Fatal("changed replay mutated frontier", found, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["pending_and_active"] != 0 {
		t.Fatal(counts, err)
	}
}

func TestKnownDiscoveryReceiptSurvivesShardMovement(t *testing.T) {
	s := workerStoreFixture(t, 2, 32, 32)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://target.test/page", Origin: "https://source.test/", Depth: 2}
	if err := s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.StageDiscovery(ctx, "before-move", []message.FetcherRequest{r}); err != nil {
		t.Fatal(err)
	}
	owner, err := s.lab.routeCapturedSite("source.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.lab.MoveShard(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if err = s.StageDiscovery(ctx, "before-move", []message.FetcherRequest{r}); err != nil {
		t.Fatal("receipt lost on movement", err)
	}
	changed := r
	changed.Depth = 1
	if err = s.StageDiscovery(ctx, "before-move", []message.FetcherRequest{changed}); err == nil {
		t.Fatal("moved receipt accepted changed replay")
	}
	_, c, found, err := s.lookup(ctx, r.URI)
	if err != nil || !found || c.Candidate.Request.Depth != 2 {
		t.Fatal("movement lost authoritative state", c, err)
	}
	if err = s.StageDiscovery(ctx, "after-move", []message.FetcherRequest{changed}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err = s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, c, found, err = s.lookup(ctx, r.URI)
	if err != nil || !found || c.Candidate.Request.Depth != 1 {
		t.Fatal("moved owner lost new work", c, err)
	}
}
