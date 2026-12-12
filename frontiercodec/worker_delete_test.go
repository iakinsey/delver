package frontiercodec

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeBlockedIdentityRemovalUpdatesAllURLIndexesAtomically(t *testing.T) {
	s := workerStoreFixture(t, 4, 8, 8)
	ctx := context.Background()
	blocked := "https://same.example.test/blocked"
	allowed := "https://same.example.test/allowed"
	for _, uri := range []string{blocked, allowed} {
		if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
	}
	owner, record, _, err := s.lookup(ctx, blocked)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.deleteBlockedIdentity(ctx, owner, record.ID); err == nil {
		t.Fatal("purge accepted unenforced block")
	}
	entries, err := protection.ParseList(blocked)
	if err != nil {
		t.Fatal(err)
	}
	config := s.policy.Configuration()
	if err = s.policy.Update(config.Revision, []protection.List{{ID: "test", Name: "Synthetic", Enabled: true, Refresh: "6h", Updated: time.Now(), Entries: entries}}, config.Rules); err != nil {
		t.Fatal(err)
	}
	if err = s.deleteBlockedIdentity(ctx, owner, record.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.deleteBlockedIdentity(ctx, owner, record.ID); err != nil {
		t.Fatal("purge replay", err)
	}
	if _, _, found, err := s.lookup(ctx, blocked); err != nil || found {
		t.Fatal("blocked primary survived", found, err)
	}
	if err = s.Admit(ctx, message.FetcherRequest{URI: blocked}); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("blocked identity resurrected", err)
	}
	page, err := s.ScanCandidates(ctx, "breadth_first", frontier.ScanCursor{}, 128)
	if err != nil || len(page.Candidates) != 1 || page.Candidates[0].Request.URI != allowed {
		t.Fatal("deleted head hid ready sibling", page, err)
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 1 || counts["current_retained_records"] != 1 || s.active.Load() != 1 {
		t.Fatal("purge counts incorrect", counts, err)
	}
}
