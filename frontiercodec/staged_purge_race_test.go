package frontiercodec

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeStagedAcknowledgmentToleratesConcurrentProtectionRemoval(t *testing.T) {
	s := workerStoreFixture(t, 4, 16, 16)
	ctx := context.Background()
	requests := []message.FetcherRequest{{URI: "https://blocked.test/page", Origin: "https://source.test/"}, {URI: "https://allowed.test/page", Origin: "https://source.test/"}}
	if err := s.StageDiscovery(ctx, "race-delivery", requests); err != nil {
		t.Fatal(err)
	}
	owner, err := s.lab.routeCapturedSite("source.test")
	if err != nil {
		t.Fatal(err)
	}
	receipt := fmt.Sprintf("discovery/%x/%08d", sha256.Sum256([]byte("race-delivery")), 0)
	snapshot, err := s.lab.LoadStageChunk(ctx, owner, receipt)
	if err != nil || len(snapshot) != 2 {
		t.Fatal(snapshot, err)
	}
	entries := []protection.Entry{{Value: "blocked.test", Domain: true}}
	cfg := s.policy.Configuration()
	if err = s.policy.Update(cfg.Revision, []protection.List{{ID: "test", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	if err = s.PurgeMatching(ctx, protection.NewMatcher(entries, nil).Matches); err != nil {
		t.Fatal(err)
	}
	if err = s.Admit(ctx, snapshot[1].Request); err != nil {
		t.Fatal(err)
	}
	n, err := s.lab.acknowledgeStaged(ctx, owner, receipt, "stale-drain-snapshot", []uint8{0, 1})
	if err != nil || n != 1 {
		t.Fatal("stale snapshot failed or double-counted purged position", n, err)
	}
	n, err = s.lab.acknowledgeStaged(ctx, owner, receipt, "stale-drain-snapshot", []uint8{0, 1})
	if err != nil || n != 0 {
		t.Fatal("replayed acknowledgement changed counters", n, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 || counts["discovery_chunks"] != 0 || counts["pending_and_active"] != 1 {
		t.Fatal(counts, err)
	}
	if err = s.lab.CommitStagedEffects(ctx, owner, receipt, "unsafe-effects", []uint8{0}, []Mutation{{Record: Record{[]byte("effect"), []byte("must-not-commit")}}}); err == nil {
		t.Fatal("strict mutation primitive silently accepted missing positions")
	}
}
