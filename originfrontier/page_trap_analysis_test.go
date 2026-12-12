package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"path/filepath"
	"strings"
	"testing"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeTrapPipelineResumesDecisionsAndRetainsExcludedPendingWork(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := trap.Default()
	path := filepath.Join(root, "queue")
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(ctx, path, ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Traps: &settings}, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err := q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	detected := false
	for round := 0; round < 20 && !detected; round++ {
		for member := 0; member < 3; member++ {
			host := fmt.Sprintf("site-%d.test", member)
			o := nativeTrapObservation(host, 0, round)
			analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: o.URI}, Success: true, HTTPCode: 200, Timestamp: int64(round + 1)}, Features: map[string]interface{}{features.AdversarialField: features.Adversarial{Structure: &o}}}
			blocked, err := q.ObserveTrapAnalysis(ctx, fmt.Sprintf("%d/%d", round, member), analysis, settings)
			if err != nil {
				t.Fatal(err)
			}
			if blocked {
				if member != 2 {
					t.Fatal("excluded before third site qualified")
				}
				detected = true
				break
			}
		}
	}
	if !detected {
		t.Fatal("controlled trap was not detected")
	}
	if blocked, err := q.TrapSiteBlocked(ctx, "https://site-0.test/"); err != nil || blocked {
		t.Fatal("fixture did not leave a queued cross-shard decision", blocked, err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	if err := q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 8; turn++ {
		worked, err := q.ProcessTrapMaintenance(ctx)
		if err != nil {
			t.Fatal("decision recovery failed", err)
		}
		if !worked {
			break
		}
	}
	for member := 0; member < 3; member++ {
		uri := fmt.Sprintf("https://site-%d.test/", member)
		if blocked, err := q.TrapSiteBlocked(ctx, uri); err != nil || !blocked {
			t.Fatal("durable target decision not applied", uri, blocked, err)
		}
		if len(policy.Match(uri)) != 0 {
			t.Fatal("trap exclusion became a workspace restriction")
		}
	}
	requests := []message.FetcherRequest{{URI: "https://site-0.test/pending"}, {URI: "https://site-1.test/pending"}, {URI: "https://site-2.test/pending"}, {URI: "https://unrelated.test/ready"}}
	if _, err := q.Discover(ctx, requests, false); err != nil {
		t.Fatal(err)
	}
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	delivery := readyGet(t, q)
	var request message.FetcherRequest
	if err := json.Unmarshal(delivery.Message, &request); err != nil {
		t.Fatal(err)
	}
	if request.URI != "https://unrelated.test/ready" {
		t.Fatal("excluded site reached dispatch", request.URI)
	}
	if err := q.SaveOutputs(delivery, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.EndTransaction(delivery, true); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 3 {
		t.Fatal("trap enforcement discarded pending URLs", counts, err)
	}
	pending, err := q.HasUnexcludedWork(ctx)
	if err != nil || pending {
		t.Fatal("retained trap work prevented drain completion", pending, err)
	}
	q.PauseDispatch(true)
	if err = q.SetTrapAllowed(ctx, "site-0.test"); err != nil {
		t.Fatal(err)
	}
	pending, err = q.HasUnexcludedWork(ctx)
	if err != nil || !pending {
		t.Fatal("restoring a trap lost its pending work", pending, err)
	}
	q.PauseDispatch(false)
	restored := readyGet(t, q)
	if err = json.Unmarshal(restored.Message, &request); err != nil || request.URI != "https://site-0.test/pending" {
		t.Fatal("restored work did not return to dispatch", request, err)
	}
	if err = q.SaveOutputs(restored, nil); err != nil {
		t.Fatal(err)
	}
	if err = q.EndTransaction(restored, true); err != nil {
		t.Fatal(err)
	}
}

func TestNativeTrapLookupUsesOtherPhysicalFamilyOwners(t *testing.T) {
	ctx := context.Background()
	q, _, _, _ := ownerEventQueue(t, 8)
	settings := trap.Default()
	o := nativeTrapObservation("first.test", 0, 0)
	result, err := q.MatchTrapOwner(ctx, o, settings)
	if err != nil || result.FamilyID != "" {
		t.Fatal(result, err)
	}
	id := trap.FamilyID(o.Signature)
	if _, err := q.ApplyTrapOwnerEvent(ctx, codec.TrapOwnerEvent{Identity: "first", FamilyID: id, At: 1, Observation: o, Settings: settings}); err != nil {
		t.Fatal(err)
	}
	variant := nativeTrapObservation("second.test", 0, 1)
	variant.Signature[0] = 900000
	result, err = q.MatchTrapOwner(ctx, variant, settings)
	if err != nil || result.FamilyID != id || result.Limited {
		t.Fatal("related structure did not reach existing physical owner", result, err)
	}
	different := nativeTrapObservation("independent.test", 9000000, 0)
	result, err = q.MatchTrapOwner(ctx, different, settings)
	if err != nil || result.FamilyID != "" {
		t.Fatal("different structure was grouped", result, err)
	}
}

func TestTrapDecisionTransferHonorsSiteOverrideAndPurgedWrapper(t *testing.T) {
	ctx := context.Background()
	q, _, _, policy := ownerEventQueue(t, 4)
	settings := trap.Default()
	q.options.Traps = &settings
	detected := false
	for round := 0; round < 20 && !detected; round++ {
		for member := 0; member < 3; member++ {
			o := nativeTrapObservation(fmt.Sprintf("site-%d.test", member), 0, round)
			result, err := q.ApplyTrapOwnerEvent(ctx, codec.TrapOwnerEvent{Identity: fmt.Sprint(round), FamilyID: trap.FamilyID(o.Signature), At: int64(round*3 + member + 1), Observation: o, Settings: settings})
			if err != nil {
				t.Fatal(err)
			}
			if result.Current != nil {
				detected = true
				break
			}
		}
	}
	if !detected {
		t.Fatal("trap fixture did not emit decisions")
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	exempt := sources[q.options.Layout.Owner("site-0.test")].Store
	if err := exempt.submitCompactCleanup(ctx, func(*spineView) ([]codec.Mutation, error) {
		return []codec.Mutation{{Record: codec.Record{Key: []byte("trap/allow/site-0.test"), Value: []byte("true")}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Trigger("https://site-1.test/", "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	match := func(raw string) bool { return strings.Contains(raw, "site-1.test") }
	if err := q.cleanNativeMetadata(ctx, match, true); err != nil {
		t.Fatal("pending decision purge failed", err)
	}
	if err := q.cleanNativeMetadata(ctx, match, false); err != nil {
		t.Fatal(err)
	}
	for turn := 0; turn < 8; turn++ {
		worked, err := q.ProcessTrapMaintenance(ctx)
		if err != nil {
			t.Fatal("purged decision wrapper prevented unrelated progress", err)
		}
		if !worked {
			break
		}
	}
	if blocked, err := q.TrapSiteBlocked(ctx, "https://site-0.test/"); err != nil || blocked {
		t.Fatal("queued decision overrode explicit exemption", blocked, err)
	}
	if blocked, err := q.TrapSiteBlocked(ctx, "https://site-2.test/"); err != nil || !blocked {
		t.Fatal("unrelated queued decision was lost", blocked, err)
	}
}
