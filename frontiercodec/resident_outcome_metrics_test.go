package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types/message"
)

func residentAggregateCounts(t *testing.T, s *ResidentFrontier) residentOutcomeCounts {
	t.Helper()
	var total residentOutcomeCounts
	for _, e := range s.engines {
		raw, err := e.Get(context.Background(), []byte("native/outcome-counts"))
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var n residentOutcomeCounts
		if err = json.Unmarshal(raw, &n); err != nil {
			t.Fatal(err)
		}
		total.Outcomes += n.Outcomes
		total.UniqueHTML += n.UniqueHTML
	}
	return total
}
func TestResidentOutcomeMetadataMatchesExistingSemantics(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			s, hints, _ := residentFrontierFixture(t, shards)
			ctx := context.Background()
			p := s.params
			p.Path = t.TempDir()
			legacy, err := frontier.OpenStore(p)
			if err != nil {
				t.Fatal(err)
			}
			defer legacy.Close()
			legacy.SetProtection(s.policy)
			reserved, err := s.ReserveBatch(ctx, hints)
			if err != nil {
				t.Fatal(err)
			}
			for i, c := range reserved {
				hash := "same-html"
				if i == 2 {
					hash = "different-html"
				}
				r := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200, ContentMD5: hash, ElapsedTimeMs: int64(10 + i), Header: map[string][]string{"content-type": {"text/html; charset=UTF-8"}}}
				if i == 3 {
					r.HTTPCode = 503
					r.Success = false
				}
				for j := 0; j < 2; j++ {
					if err = s.Outcome(r); err != nil {
						t.Fatal(err)
					}
					if err = legacy.RecordOutcomeMetadata(ctx, outcomeDelivery(r), r, c.Request.Host); err != nil {
						t.Fatal(err)
					}
				}
			}
			got := residentAggregateCounts(t, s)
			want, err := legacy.Counts()
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcomes != want["terminal_outcomes"] || got.UniqueHTML != want["unique_html"] || got.UniqueHTML != 2 {
				t.Fatal(got, want)
			}
			gotScores, err := s.readRewardProjection(hints)
			if err != nil {
				t.Fatal(err)
			}
			expected, err := legacy.Scores(hints)
			if err != nil {
				t.Fatal(err)
			}
			for host, value := range expected {
				if math.Abs(value-gotScores[host]) > 1e-15 {
					t.Fatal(host, value, gotScores)
				}
			}
		})
	}
}
func TestResidentOutcomeMetadataConcurrentReplayDoesNotMultiplyCounts(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	r := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200, ContentMD5: "one", Header: map[string][]string{"Content-Type": {"text/html"}}}
	var wg sync.WaitGroup
	failures := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); failures <- s.Outcome(r) }()
	}
	wg.Wait()
	close(failures)
	for e := range failures {
		if e != nil {
			t.Fatal(e)
		}
	}
	if got := residentAggregateCounts(t, s); got.Outcomes != 1 || got.UniqueHTML != 1 {
		t.Fatal(got)
	}
}

func TestResidentAnalysisUsesNativeDetectorAndStableDelivery(t *testing.T) {
	s, hints, _ := residentFrontierFixture(t, 4)
	ctx := context.Background()
	settings := repetition.Default()
	detector, err := NewDetector(s.lab, frontier.EvidenceAnalyzer{Repeated: settings, Epoch: "synthetic", Clock: s.now}, s.policy)
	if err != nil {
		t.Fatal(err)
	}
	s.detector = detector
	c, err := s.Reserve(ctx, hints[0])
	if err != nil {
		t.Fatal(err)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200, ContentMD5: "analysis", Header: map[string][]string{"Content-Type": {"text/html"}}}}
	for i := 0; i < 2; i++ {
		if _, err = s.AccumulateAnalysis(ctx, "analysis-delivery", analysis, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := residentAggregateCounts(t, s); got.Outcomes != 1 || got.UniqueHTML != 1 {
		t.Fatal(got)
	}
	prepared, err := detector.prepareNativeEvidence(ctx, "analysis-delivery\x00"+outcomeDelivery(analysis.FetcherResponse), analysis, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var stored detectorDeliveryReceipt
	err = detector.read(ctx, func(tx *evidenceTransaction) error { return tx.Read(prepared.key, &stored) })
	if err != nil || stored.Completed != 7 || stored.Digest != prepared.digest {
		t.Fatal(stored, err)
	}
	changed := analysis
	changed.Features = map[string]interface{}{"synthetic": "changed"}
	if _, err = s.AccumulateAnalysis(ctx, "analysis-delivery", changed, nil); err == nil {
		t.Fatal("changed evidence replay accepted")
	}
}

func TestResidentMetadataPartialCommitRecoversBeforeWorkers(t *testing.T) {
	for _, boundary := range []int{1, 2, 3} {
		t.Run(fmt.Sprint(boundary), func(t *testing.T) {
			s, hints, root := residentFrontierFixture(t, 1)
			ctx := context.Background()
			c, err := s.Reserve(ctx, hints[0])
			if err != nil {
				t.Fatal(err)
			}
			response := message.FetcherResponse{FetcherRequest: c.Request, Success: true, HTTPCode: 200, ContentMD5: "recovery", Header: map[string][]string{"Content-Type": {"text/html"}}}
			// URL outcome is already durable; fail each of the metadata commit stages.
			receipt, err := s.applyResidentOutcome(ctx, response)
			if err != nil {
				t.Fatal(err)
			}
			physical := s.lab.shards[0]
			physical.mu.Lock()
			base := physical.engine
			// checkedCommitFault is used only under the physical writer in this test.
			fault := &checkedCommitFault{Engine: base, failAt: boundary}
			physical.engine = fault
			physical.mu.Unlock()
			if err = s.projectResidentOutcome(ctx, response, receipt); err == nil {
				t.Fatal("fault not injected")
			}
			if fault.calls != boundary {
				t.Fatalf("fault boundary not reached: calls=%d expected=%d", fault.calls, boundary)
			}
			physical.mu.Lock()
			physical.engine = base
			physical.mu.Unlock()
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			lab, err := Open(root)
			if err != nil {
				t.Fatal(err)
			}
			defer lab.Close()
			var initial []ResidentChange
			for i, h := range hints {
				row, e := CandidatePending(CandidateRecord{ID: int64(i + 1), Candidate: h})
				if e != nil {
					t.Fatal(e)
				}
				initial = append(initial, ResidentChange{Row: row, State: "pending"})
			}
			next, err := NewResidentFrontier(ctx, lab, s.params, s.policy, nil, initial, 4, 32<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer next.Close()
			if err = next.Outcome(response); err != nil {
				t.Fatal(err)
			}
			if got := residentAggregateCounts(t, next); got.Outcomes != 1 || got.UniqueHTML != 1 {
				t.Fatal(got)
			}
		})
	}
}
