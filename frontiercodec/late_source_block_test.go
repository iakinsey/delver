package frontiercodec

import (
	"context"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestLateBlockedSourceDoesNotDiscardEligibleStagedDestination(t *testing.T) {
	s := workerStoreFixture(t, 4, 16, 16)
	ctx := context.Background()
	r := message.FetcherRequest{URI: "https://eligible.test/page", Origin: "https://late-source.test/"}
	if err := s.StageDiscovery(ctx, "late-source-delivery", []message.FetcherRequest{r}); err != nil {
		t.Fatal(err)
	}
	owner, err := s.lab.routeCapturedSite("eligible.test")
	if err != nil {
		t.Fatal(err)
	}
	old := s.lab.shards[owner.Shard].engine
	hook := &evidenceInvalidatingEngine{Engine: old, invalidate: func() error {
		cfg := s.policy.Configuration()
		return s.policy.Update(cfg.Revision, []protection.List{{ID: "late", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: []protection.Entry{{Value: "late-source.test", Domain: true}}}}, cfg.Rules)
	}}
	s.lab.shards[owner.Shard].engine = hook
	n, err := s.DrainDiscovery(ctx, 1)
	if err != nil || n != 1 {
		t.Fatal("sanitized discovery did not recover in its bounded pass", n, err)
	}
	_, record, found, err := s.lookup(ctx, r.URI)
	if err != nil || !found || record.Candidate.Request.Origin != "" {
		t.Fatal("source retained or destination lost", found, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || s.active.Load() != 1 {
		t.Fatal("receipt or capacity changed", counts, err)
	}
}
