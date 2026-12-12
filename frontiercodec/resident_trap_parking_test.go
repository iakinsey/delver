package frontiercodec

import (
	"context"
	"errors"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentTrapParkingRetainsRequestsAndFreesUnrelatedCapacity(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	settings := repetition.Default()
	settings.Mode = "off"
	d, err := NewDetector(s.lab, frontier.EvidenceAnalyzer{Repeated: settings}, s.policy)
	if err != nil {
		t.Fatal(err)
	}
	s.detector = d
	owner, _, _ := s.owner(hints[0].Request.URI)
	if err = s.lab.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("trap/blocked/a.test"), []byte("true")}}}); err != nil {
		t.Fatal(err)
	}
	page, err := s.ScanOriginPublicationCandidates(ctx, "host_diverse", "", frontier.ScanCursor{}, 128, 128, nil, nil)
	if err != nil || len(page.Trapped) != 2 || len(page.Candidates) != 2 {
		t.Fatal(page, err)
	}
	for i := 0; i < 2; i++ {
		if err = s.ParkTraps(ctx, page.Trapped); err != nil {
			t.Fatal(err)
		}
	}
	s.capacity.Lock()
	active, siteCount := s.active, s.sites["a.test"]
	s.capacity.Unlock()
	if active != 2 || siteCount != 0 {
		t.Fatal("parking leaked or double-released capacity", active, siteCount)
	}
	_, actor, _ := s.owner(hints[0].Request.URI)
	if _, err = actor.CurrentRequest(ctx, hints[0].Request.URI); !errors.Is(err, ErrNotFound) {
		t.Fatal("trap still resident", err)
	}
	current, err := LoadResidentCurrent(ctx, s.engines[owner.Shard], 1, s.policy)
	if err != nil || !current.Record.TrapExcluded || current.Record.Candidate.State != "pending" || current.Record.Candidate.Request.RequestID != hints[0].Request.RequestID {
		t.Fatal("parked work lost", current, err)
	}
	got, err := s.Candidates(ctx, "breadth_first", "", 128)
	if err != nil || len(got) != 2 {
		t.Fatal(got, err)
	}
}
func TestResidentChangedExtensionPolicyCompletesPendingExclusion(t *testing.T) {
	s, _, _ := residentFrontierFixture(t, 2)
	ctx := context.Background()
	uri := "https://files.test/document.pdf"
	if err := s.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
		t.Fatal(err)
	}
	s.params.ExcludedExtensions = []string{"pdf"}
	page, err := s.ScanOriginPublicationCandidates(ctx, "breadth_first", "", frontier.ScanCursor{}, 128, 128, nil, nil)
	if err != nil || len(page.Excluded) != 1 {
		t.Fatal(page, err)
	}
	c := page.Excluded[0]
	if err = s.Outcome(message.FetcherResponse{FetcherRequest: c.Request, FailureClass: "excluded"}); err != nil {
		t.Fatal(err)
	}
	pending, _, err := s.Pending(ctx, "", 128)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range pending {
		if v.Request.URI == uri {
			t.Fatal("excluded URL still pending")
		}
	}
}
