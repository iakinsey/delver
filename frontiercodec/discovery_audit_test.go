package frontiercodec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
	"testing"
)

func auditRows(t *testing.T, values ...any) *bytes.Buffer {
	t.Helper()
	b := new(bytes.Buffer)
	for _, v := range values {
		if err := json.NewEncoder(b).Encode(v); err != nil {
			t.Fatal(err)
		}
	}
	return b
}
func TestDiscoveryAuditDistinguishesIdentityStateAndEffects(t *testing.T) {
	policy := checkedPolicy(t).RecoveryPolicy()
	row := func(uri string, id uint64, depth int) frontier.ReplayStagedRecord {
		return frontier.ReplayStagedRecord{Key: "staged/4abc/00000001", Receipt: "delivery", Canonical: uri, ID: id, Request: message.FetcherRequest{URI: uri, Origin: "https://source.test/", Depth: depth}}
	}
	known := row("https://known.test/", 1, 5)
	better := known
	better.Request.Depth = 1
	unknown := row("https://unknown.test/", 0, 5)
	reference := row("https://reference.test/", 9, 5)
	primary := frontier.ReplayPrimaryRecord{ID: 1, Candidate: frontier.Candidate{NormalPinned: true, State: "pending", Request: known.Request}}
	got, err := AuditDiscoveryWork(context.Background(), auditRows(t, known, known, better, unknown, reference), auditRows(t, primary), policy, "")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Complete || got.Events != 5 || got.UniqueURLs != 3 || got.ExactRepeatedEvents != 1 || got.ExactRequestVariants != 4 || got.RetainedStateEvents != 3 || got.ReferenceOnlyEvents != 1 || got.UnretainedUniqueURLs != 2 {
		t.Fatalf("incorrect work accounting: %+v", got)
	}
	if got.NormalPinnedNeutralCandidates != 2 || got.NoTraversalEffectEvents != 2 || got.BetterTraversalEvents != 1 {
		t.Fatalf("better path confused with duplicate: %+v", got)
	}
	// A source-dependent classification is not declared neutral merely because
	// the incoming URL and traversal match a retained record.
	primary.Candidate.NormalPinned = false
	got, err = AuditDiscoveryWork(context.Background(), auditRows(t, known), auditRows(t, primary), policy, "")
	if err != nil || got.NormalPinnedNeutralCandidates != 0 || got.ProvenanceChecksRequired != 1 {
		t.Fatal(got, err)
	}
	primary.Candidate.NormalPinned = true
	primary.Candidate.State = "excluded"
	got, err = AuditDiscoveryWork(context.Background(), auditRows(t, known), auditRows(t, primary), policy, "")
	if err != nil || got.NormalPinnedNeutralCandidates != 0 {
		t.Fatal("excluded record needs policy-specific handling", got, err)
	}
}
func TestDiscoveryAuditRejectsMismatchedIDsAndCancellation(t *testing.T) {
	policy := checkedPolicy(t).RecoveryPolicy()
	r := frontier.ReplayStagedRecord{Key: "staged/0abc/00000000", Receipt: "delivery", ID: 1, Canonical: "https://one.test/", Request: message.FetcherRequest{URI: "https://one.test/"}}
	p := frontier.ReplayPrimaryRecord{ID: 2, Candidate: frontier.Candidate{Request: r.Request}}
	if got, err := AuditDiscoveryWork(context.Background(), auditRows(t, r), auditRows(t, p), policy, ""); err == nil || got.Complete {
		t.Fatal("mismatched capture accepted", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AuditDiscoveryWork(ctx, auditRows(t, r), auditRows(t, p), policy, ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
