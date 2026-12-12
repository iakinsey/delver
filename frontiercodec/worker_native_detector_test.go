package frontiercodec

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeWorkerAdmissionUsesNativeEvidenceAndNormalProvenance(t *testing.T) {
	for _, memoize := range []bool{false, true} {
		for _, finishKnown := range []bool{false, true} {
			t.Run(fmt.Sprint(memoize, "/", finishKnown), func(t *testing.T) { nativeWorkerAdmissionEvidenceAndProvenance(t, memoize, finishKnown) })
		}
	}
}
func nativeWorkerAdmissionEvidenceAndProvenance(t *testing.T, memoize, finishKnown bool) {
	s := preparedEvidenceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.lab.workerStarted.Store(false)
	if err := s.lab.RebuildHostRouting(ctx, s.evidence.EvidenceConfiguration(), s.policy, nil); err != nil {
		t.Fatal(err)
	}
	if memoize || finishKnown {
		if err := s.lab.EnableConcurrentEvidence(); err != nil {
			t.Fatal(err)
		}
		if memoize {
			if err := s.lab.EnableURLReadMemoization(); err != nil {
				t.Fatal(err)
			}
		}
		if finishKnown {
			if err := s.lab.EnableKnownDiscoveryCompletion(); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.lab.workerStarted.Store(true)
	var err error
	s.detector, err = NewDetector(s.lab, s.evidence.EvidenceConfiguration(), s.policy)
	if err != nil {
		t.Fatal(err)
	}
	settings := repetition.Default()
	s.params.RepeatedPages = &settings
	body := "harmless synthetic material covering astronomy literature music engineering history"
	for i := 0; i < 3; i++ {
		host := fmt.Sprintf("source-%d.test", i)
		uri := "https://" + host + "/"
		signature := make(trap.HashVector, 64)
		for j := range signature {
			signature[j] = uint64(j + 1)
		}
		o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20}
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, Host: host}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{features.TextField: body, features.AdversarialField: features.Adversarial{Structure: &o}}}
		if _, err = s.detector.AccumulateEvidence(ctx, fmt.Sprint(i), c, features.URIs{"https://destination.test/"}, true); err != nil {
			t.Fatal(err)
		}
	}
	if id, _, err := s.evidence.EvidenceSource(ctx, "https://source-0.test/"); err != nil || id != 0 {
		t.Fatal("fixture wrote legacy metadata", id, err)
	}
	r := message.FetcherRequest{URI: "https://target.test/page", Origin: "https://source-0.test/"}
	if err = s.Admit(ctx, r); err != nil {
		t.Fatal(err)
	}
	_, before, found, err := s.lookup(ctx, r.URI)
	if err != nil || !found || !before.Candidate.Repeated {
		t.Fatal("native classification ignored", found, err, before.Candidate)
	}
	if finishKnown {
		err = s.StageDiscovery(ctx, "normal-known-discovery", []message.FetcherRequest{{URI: r.URI}})
	} else {
		err = s.Admit(ctx, message.FetcherRequest{URI: r.URI})
	}
	if err != nil {
		t.Fatal(err)
	}
	_, after, found, err := s.lookup(ctx, r.URI)
	if err != nil || !found || after.Candidate.Repeated || !after.Candidate.NormalPinned || before.ID != after.ID || before.Candidate.Sequence != after.Candidate.Sequence {
		t.Fatal("normal provenance or identity changed", found, err)
	}
	batch := []message.FetcherRequest{{URI: "https://other-a.test/", Origin: r.Origin}, {URI: "https://other-b.test/", Origin: r.Origin}}
	for _, err := range s.AdmitBatch(ctx, batch) {
		if err != nil {
			t.Fatal(err)
		}
	}
	var hints []frontier.Candidate
	for _, r := range batch {
		_, record, found, err := s.lookup(ctx, r.URI)
		if err != nil || !found || !record.Candidate.Repeated {
			t.Fatal("batch native classification ignored", err)
		}
		hints = append(hints, record.Candidate)
	}
	reserved, err := s.ReserveBatch(ctx, hints)
	if err != nil || len(reserved) != 2 {
		t.Fatal("native publication failed", len(reserved), err)
	}
	if n, err := s.PublishedBatch(ctx, reserved); err != nil || n != 2 {
		t.Fatal("native publication acknowledgment failed", n, err)
	}
	if _, err := s.Reserve(ctx, after.Candidate); err != nil {
		t.Fatal("native single reservation failed", err)
	}
	for _, owner := range s.owners() {
		var after []byte
		for {
			var rows []Record
			if err = s.lab.WithReadView(ctx, owner, func(r Reader) error { var err error; rows, err = r.Scan(ctx, nil, after, 128); return err }); err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if strings.Contains(string(row.Value), body) {
					t.Fatal("plaintext persisted in native metadata")
				}
			}
			if len(rows) < 128 {
				break
			}
			after = append(after[:0], rows[len(rows)-1].Key...)
		}
	}
}
