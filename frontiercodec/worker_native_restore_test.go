package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeDetectorParkingRestorationAndProtectionPurgePreserveState(t *testing.T) {
	s := preparedEvidenceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.lab.workerStarted.Store(false)
	if err := s.lab.RebuildHostRouting(ctx, s.evidence.EvidenceConfiguration(), s.policy, nil); err != nil {
		t.Fatal(err)
	}
	s.lab.workerStarted.Store(true)
	var err error
	s.detector, err = NewDetector(s.lab, s.evidence.EvidenceConfiguration(), s.policy)
	if err != nil {
		t.Fatal(err)
	}
	originals := map[string]CandidateRecord{}
	for i := 0; i < 6; i++ {
		uri := fmt.Sprintf("https://trapped.test/page/%d", i)
		if err = s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
		_, record, _, err := s.lookup(ctx, uri)
		if err != nil {
			t.Fatal(err)
		}
		originals[uri] = record
	}
	owner, err := s.lab.routeCapturedSite("trapped.test")
	if err != nil {
		t.Fatal(err)
	}
	decision, _ := json.Marshal(frontier.TrapDecision{Site: "trapped.test", Reason: "synthetic", Settings: trap.Default()})
	if err = s.lab.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("trap/blocked/trapped.test"), decision}}}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ScanCandidates(ctx, "breadth_first", frontier.ScanCursor{}, 128)
	if err != nil || len(page.Trapped) == 0 {
		t.Fatal("native trap head missing", err)
	}
	if err = s.ParkOriginTraps(ctx, page.Trapped); err != nil {
		t.Fatal(err)
	}
	counts, err := s.Counts()
	if err != nil || counts["trap_parked"] != 6 || s.active.Load() != 0 {
		t.Fatal("parking lost work or capacity", counts, err)
	}
	if err = s.Admit(ctx, message.FetcherRequest{URI: "https://unrelated.test/"}); err != nil {
		t.Fatal(err)
	}
	if err = s.RestoreTrap(ctx, "trapped.test"); err != nil {
		t.Fatal(err)
	}
	for pass := 0; pass < 4; pass++ {
		if err = s.DrainParked(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	counts, err = s.Counts()
	if err != nil || counts["trap_parked"] != 0 || s.active.Load() != 7 {
		t.Fatal("restoration did not recover capacity", counts, err)
	}
	for uri, want := range originals {
		_, got, found, err := s.lookup(ctx, uri)
		if err != nil || !found || got.ID != want.ID || got.Candidate.Sequence != want.Candidate.Sequence || got.Candidate.State != "pending" {
			t.Fatal("restoration changed identity or order", found, err)
		}
	}
	entries := []protection.Entry{{Value: "trapped.test", Domain: true}}
	cfg := s.policy.Configuration()
	if err = s.policy.Update(cfg.Revision, []protection.List{{ID: "block", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	if err = s.policy.WaitWrites(ctx); err != nil {
		t.Fatal(err)
	}
	match := protection.NewMatcher(entries, nil).Matches
	if err = s.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = s.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	counts, err = s.Counts()
	if err != nil || counts["current_retained_records"] != 1 || s.active.Load() != 1 {
		t.Fatal("purge lost unrelated state", counts, err)
	}
	if err = s.Admit(ctx, message.FetcherRequest{URI: "https://trapped.test/new"}); err != protection.ErrBlocked {
		t.Fatal("blocked rediscovery accepted", err)
	}
}
