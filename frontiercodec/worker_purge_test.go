package frontiercodec

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestNativePurgeSanitizesCrossShardStagingAndRetainsUnrelatedDiscoveries(t *testing.T) {
	s := workerStoreFixture(t, 4, 1, 1)
	ctx := context.Background()
	source := "https://blocked-source.test/page"
	target := "https://blocked-target.test/page"
	allowed := "https://unrelated.test/page"
	if err := s.Admit(ctx, message.FetcherRequest{URI: source}); err != nil {
		t.Fatal(err)
	}
	requests := []message.FetcherRequest{{URI: target, Origin: source, ScopeRoot: source, Depth: 2}, {URI: allowed, Origin: source, ScopeRoot: source, Depth: 3}}
	if err := s.StageDiscovery(ctx, "original-delivery", requests); err != nil {
		t.Fatal(err)
	}
	if counts, err := s.Counts(); err != nil || counts["deferred_discoveries"] != 2 {
		t.Fatal("staging hidden from completion", counts, err)
	}
	entries := []protection.Entry{{Value: "blocked-source.test", Domain: true}, {Value: "blocked-target.test", Domain: true}}
	cfg := s.policy.Configuration()
	if err := s.policy.Update(cfg.Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	match := protection.NewMatcher(entries, nil).Matches
	if err := s.VerifyNoMatches(ctx, match); err == nil {
		t.Fatal("verification passed before purge")
	}
	for i := 0; i < 2; i++ {
		if err := s.PurgeMatching(ctx, match); err != nil {
			t.Fatal("purge/replay", i, err)
		}
	}
	if err := s.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	if counts, err := s.Counts(); err != nil || counts["deferred_discoveries"] != 1 {
		t.Fatal("purge lost surviving staged count", counts, err)
	}
	// Replaying the same immutable upstream delivery after filtering changes must
	// not recreate purged entries or fail because the surviving subset changed.
	if err := s.StageDiscovery(ctx, "original-delivery", requests); err != nil {
		t.Fatal("post-purge delivery replay", err)
	}
	for i := 0; i < 12; i++ {
		if _, err := s.DrainDiscovery(ctx, 128); err != nil {
			t.Fatal(err)
		}
	}
	_, record, found, err := s.lookup(ctx, allowed)
	if err != nil || !found || record.Candidate.Request.Origin != "" || record.Candidate.Request.ScopeRoot != "" || record.Candidate.Request.Depth != 3 {
		t.Fatal("purge lost or contaminated unrelated discovery", record, found, err)
	}
	if counts, err := s.Counts(); err != nil || counts["deferred_discoveries"] != 0 {
		t.Fatal("drained staging counter leaked", counts, err)
	}
	for _, uri := range []string{source, target} {
		if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); !errors.Is(err, protection.ErrBlocked) {
			t.Fatal("blocked work resurrected", err)
		}
	}
	if err := s.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
}

func TestCleanPurgeRecordsDoNotJoinUnrelatedWriter(t *testing.T) {
	s := workerStoreFixture(t, 1, 8, 8)
	ctx := context.Background()
	uri := "https://unrelated.test/page"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	owner, err := s.lab.routeCapturedSite("unrelated.test")
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	joined := make(chan error, 1)
	go func() { joined <- s.lab.WithOwner(owner, func(Engine) error { close(entered); <-release; return nil }) }()
	<-entered
	result := make(chan error, 1)
	pending := true
	defer func() {
		close(release)
		if err := <-joined; err != nil {
			t.Error(err)
		}
		if pending {
			if err := <-result; err != nil {
				t.Error(err)
			}
		}
	}()
	go func() { result <- s.PurgeMatching(ctx, func(string) bool { return false }) }()
	select {
	case err := <-result:
		pending = false
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Error("clean purge record waited for an unrelated shard writer")
	}
}

func TestNativePurgeClearsBlockedProvenanceWithoutLosingPendingWork(t *testing.T) {
	s := workerStoreFixture(t, 2, 8, 8)
	ctx := context.Background()
	uri := "https://independent.test/page"
	source := "https://blocked-referrer.test/start"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri, Origin: source, ScopeRoot: source, Depth: 4, Hops: 2}); err != nil {
		t.Fatal(err)
	}
	_, before, found, err := s.lookup(ctx, uri)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	entries := []protection.Entry{{Value: "blocked-referrer.test", Domain: true}}
	cfg := s.policy.Configuration()
	if err := s.policy.Update(cfg.Revision, []protection.List{{ID: "synthetic", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, cfg.Rules); err != nil {
		t.Fatal(err)
	}
	match := protection.NewMatcher(entries, nil).Matches
	if err := s.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	_, after, found, err := s.lookup(ctx, uri)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if after.ID != before.ID || after.Candidate.Sequence != before.Candidate.Sequence || after.Candidate.State != before.Candidate.State || after.Candidate.Request.Depth != 4 || after.Candidate.Request.Hops != 2 {
		t.Fatal("unrelated pending work changed", before, after)
	}
	if after.Candidate.Request.Origin != "" || after.Candidate.Request.ScopeRoot != "" || !after.Candidate.NormalPinned || after.Candidate.Repeated {
		t.Fatal("blocked provenance remained", after)
	}
}
