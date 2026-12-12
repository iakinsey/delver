package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func gatewayAnalysis(host string) message.CompositeAnalysis {
	uri := "http://" + host + "/"
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = ^uint64(i)
	}
	return message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, ScopeRoot: uri}, Success: true, HTTPCode: 200, Timestamp: 1}, Features: map[string]interface{}{features.UrlField: features.URIs{"https://destination.test/"}, features.AdversarialField: features.Adversarial{Structure: &trap.Observation{Site: host, URI: uri, Signature: signature, Tokens: 40}}}}
}

func TestNativeGatewayAnalysisRetainsLegacyChecksOnAllShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			settings := trap.Default()
			receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
			if e != nil {
				t.Fatal(e)
			}
			defer receiver.Close()
			open := func() *PagedQueue {
				q, e := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Traps: &settings}, shards)
				if e != nil {
					t.Fatal(e)
				}
				if e = q.BindReportProjection(receiver); e != nil {
					q.Close()
					t.Fatal(e)
				}
				return q
			}
			q := open()
			defer func() { q.Close() }()
			for n := 0; n < 7; n++ {
				host := fmt.Sprintf("gateway-%d.test", n)
				analysis := gatewayAnalysis(host)
				for replay := 0; replay < 2; replay++ {
					handled, e := q.CommitAnalysis(ctx, fmt.Sprintf("delivery-%d", n), analysis, []message.FetcherRequest{{URI: "https://destination.test/"}}, []report.URL{{URI: "https://destination.test/", Origin: analysis.URI}})
					if e != nil || !handled {
						t.Fatal("analysis failed", n, handled, e)
					}
					blocked, e := q.TrapSiteBlocked(ctx, analysis.URI)
					if e != nil || blocked != (n >= 5) {
						t.Fatal("gateway check changed", n, blocked, e)
					}
				}
			}
			if blocked, e := q.TrapSiteBlocked(ctx, "https://destination.test/"); e != nil || blocked {
				t.Fatal("gateway target was excluded", blocked, e)
			}
			if e = q.Close(); e != nil {
				t.Fatal(e)
			}
			q = open()
			for turn := 0; turn < 20; turn++ {
				work, e := q.ProcessTrapMaintenance(ctx)
				if e != nil {
					t.Fatal(e)
				}
				if !work {
					break
				}
			}
			decisions, e := q.TrapDecisions(ctx)
			if e != nil || len(decisions) != 2 {
				t.Fatal("decisions lost on restart", len(decisions), e)
			}
			for _, d := range decisions {
				if d.Reason != "duplicate_gateway_structure_and_destination" || d.Gateway == nil || len(d.Gateway.Representatives) != 5 {
					t.Fatal("missing gateway measurements", d)
				}
			}
			if e = q.SetTrapAllowed(ctx, "gateway-5.test"); e != nil {
				t.Fatal(e)
			}
			blocked, e := q.observeGatewayAnalysis(ctx, "delivery-5", gatewayAnalysis("gateway-5.test"), settings)
			if e != nil || blocked {
				t.Fatal("replay defeated exemption", blocked, e)
			}
		})
	}
}

func TestNativeGatewayImportKeepsRepresentativesAndPurgesNewMetadata(t *testing.T) {
	ctx := context.Background()
	q, stores, _, policy := ownerEventQueue(t, 4)
	settings := trap.Default()
	q.options.Traps = &settings
	first := gatewayAnalysis("gateway-0.test")
	observation, e := frontier.PrepareGatewayObservation(ctx, first, features.URIs{"https://destination.test/"}, &settings, policy)
	if e != nil || observation == nil {
		t.Fatal(e)
	}
	cluster := frontier.GatewayCluster{Destination: observation.Destination, Members: 5}
	for n := 0; n < 5; n++ {
		host := fmt.Sprintf("gateway-%d.test", n)
		cluster.Representatives = append(cluster.Representatives, host)
		// The old key order encounters membership before the cluster itself.
		row := frontier.ReplayDetectorRecord{Key: "trap/gateway-member/" + host + "/" + observation.ID, Value: json.RawMessage("true")}
		for replay := 0; replay < 2; replay++ {
			if e = q.ImportLegacyDetectorRecord(ctx, "legacy", row); e != nil {
				t.Fatal(e)
			}
		}
	}
	raw, _ := json.Marshal(cluster)
	if e = q.ImportLegacyDetectorRecord(ctx, "legacy", frontier.ReplayDetectorRecord{Key: "trap/gateway/" + observation.ID, Value: raw}); e != nil {
		t.Fatal(e)
	}
	for n := 0; n < 7; n++ {
		host := fmt.Sprintf("gateway-%d.test", n)
		blocked, e := q.observeGatewayAnalysis(ctx, fmt.Sprint(n), gatewayAnalysis(host), settings)
		if e != nil || blocked != (n >= 5) {
			t.Fatal("import changed gateway eligibility", n, blocked, e)
		}
	}
	_, e = policy.Trigger("http://gateway-6.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	match := func(uri string) bool { return strings.Contains(uri, "gateway-6.test") }
	for _, s := range stores {
		if e = s.CleanupCompactEvidence(ctx, match, true); e != nil {
			t.Fatal("gateway cleanup failed", e)
		}
		if e = s.CleanupCompactEvidence(ctx, match, false); e != nil {
			t.Fatal("gateway metadata survived cleanup", e)
		}
	}
	if _, e = q.observeGatewayAnalysis(ctx, "blocked-replay", gatewayAnalysis("gateway-6.test"), settings); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal("gateway replay bypassed protection", e)
	}
}
