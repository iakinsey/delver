package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestSmallSourcePartsResumeLegacyFirstReceiptWithoutReslicing(t *testing.T) {
	testSourcePartReplay(t, 0)
}

func TestSmallSourcePartsResumeNewFirstReceiptWithoutDuplicating(t *testing.T) {
	testSourcePartReplay(t, 1)
}

func testSourcePartReplay(t *testing.T, version int) {
	legacy := version == 0
	t.Helper()
	ctx := context.Background()
	q, _ := parallelRoutingQueue(t)
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	sourceHost, host := routingSiteForOwner(t, q, 3), routingSiteForOwner(t, q, 0)
	uri := "http://" + sourceHost + "/"
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: 1}}
	record := report.RecordFromAnalysis("legacy", analysis)
	groups := make([]nativeAnalysisGroup, len(sources))
	groups[3].record, groups[3].visited = &record, []string{uri}
	for i := 0; i < 640; i++ {
		work := Work{URL: fmt.Sprintf("http://%s/%d", host, i), Origin: "http://" + host, Site: host}
		groups[0].puts = append(groups[0].puts, readyCommand{work: work})
		groups[0].edges = append(groups[0].edges, report.URL{URI: work.URL, Origin: uri})
	}
	// Literal original first chunk, independent of the new chunk builder.
	part := RoutingPart{Target: sources[0].Source, Edges: groups[0].edges[:128]}
	for _, put := range groups[0].puts[:128] {
		part.Work = append(part.Work, put.work)
	}
	first := NativeEffects{Record: &record, Visited: []string{uri}, Routing: &NativeRouting{Source: uri, Parts: []RoutingPart{part}}}
	if !legacy {
		first.Routing.Version = uint8(version)
		size := 16
		if version == 2 {
			size = 64
		}
		first.Routing.Parts = nil
		for start := 0; start < 128; start += size {
			first.Routing.Parts = append(first.Routing.Parts, RoutingPart{Target: part.Target, Work: part.Work[start : start+size], Edges: part.Edges[start : start+size]})
		}
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	first.Identity = fmt.Sprintf("source-analysis-%x-0-%x", sha256.Sum256([]byte("legacy")), sha256.Sum256(raw))
	first.AccountURLs = true
	if _, err := sources[3].Store.CommitEffects(ctx, first); err != nil {
		t.Fatal(err)
	}
	options, layout, receiver := q.options, q.options.Layout, q.reportReceiver.Load()
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	// Create the actual old six-counter fixture while every owner is closed.
	if legacy {
		db, err := pebble.Open(layout.Shards[3].Path, &pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		values, closeValues, err := db.Get([]byte("totals"))
		if err != nil {
			t.Fatal(err)
		}
		var totals []uint64
		err = json.Unmarshal(values, &totals)
		closeValues.Close()
		if err != nil {
			t.Fatal(err)
		}
		values, _ = json.Marshal(totals[:6])
		b := db.NewBatch()
		b.Set([]byte("totals"), values, nil)
		b.Set([]byte("format"), []byte("resident-spine-11"), nil)
		if err := b.Commit(pebble.Sync); err != nil {
			t.Fatal(err)
		}
		b.Close()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	q, err = OpenSpineCaptureQueue(ctx, filepath.Dir(layout.Shards[0].Path), options, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	wantUntracked, wantParts, wantWork, wantSize := int64(0), uint64(40), int64(640), 16
	if legacy {
		wantUntracked, wantParts, wantWork, wantSize = 1, 5, 512, 128
	} else if version == 2 {
		wantParts, wantSize = 10, 64
	}
	if got := q.Performance()["native_routing_untracked_parts"]; got != wantUntracked {
		t.Fatal("legacy work was silently represented as empty", got)
	}
	sources, err = q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	for replay := 0; replay < 2; replay++ {
		if err := q.commitRoutedAnalysis(ctx, "legacy", sources, 3, groups); err != nil {
			t.Fatal(err)
		}
	}
	if q.routingDebt() != wantParts || q.Performance()["native_routing_tracked_pending_work"] != wantWork {
		t.Fatal("legacy replay changed receipt layout or counted old work twice", q.routingDebt())
	}
	parts, err := sources[3].Store.RoutingParts(ctx, 0, 128)
	if err != nil || len(parts) != int(wantParts) {
		t.Fatal("legacy chunks were resliced", len(parts), err)
	}
	for _, part := range parts {
		if len(part.Work) != wantSize {
			t.Fatal("legacy chunk shape changed", len(part.Work))
		}
	}
	drainNativeProjection(t, ctx, q)
	metrics := q.Performance()
	if q.routingDebt() != 0 || metrics["native_routing_tracked_pending_work"] != 0 || metrics["native_routing_untracked_parts"] != 0 {
		t.Fatal("legacy drain did not clear exact and unknown debt")
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 640 {
		t.Fatal("legacy replay lost or duplicated discoveries", counts["pending_and_active"], err)
	}
	if err := q.commitRoutedAnalysis(ctx, "legacy", sources, 3, groups); err != nil || q.routingDebt() != 0 {
		t.Fatal("completed source receipts resurrected routing", q.routingDebt(), err)
	}
}

func TestRoutingVersionRejectsOversizedAndUnknownInputBeforeCommit(t *testing.T) {
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "shard"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	part := RoutingPart{Target: "destination"}
	for i := 0; i < 65; i++ {
		part.Work = append(part.Work, Work{URL: fmt.Sprintf("http://target.test/%d", i), Origin: "http://target.test", Site: "target.test"})
	}
	for _, version := range []uint8{1, 2, 3} {
		_, err := s.CommitEffects(context.Background(), NativeEffects{Identity: fmt.Sprint(version), Routing: &NativeRouting{Source: "http://source.test/", Parts: []RoutingPart{part}, Version: version}})
		if err == nil {
			t.Fatal("invalid routing version admitted work", version)
		}
	}
	if s.syncCommits.Load() != 0 || s.view.Load().RoutingRecords != 0 || s.view.Load().RoutingWork != 0 {
		t.Fatal("invalid routing input committed state")
	}
}

func TestMediumSourcePartsResumeWithoutDuplicates(t *testing.T) { testSourcePartReplay(t, 2) }

func TestVersionTwoRoutingRequiresNewFormatBeforeResume(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "shard")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	input := NativeEffects{Identity: "medium-layout", Routing: &NativeRouting{Source: "http://source.test/", Version: 2, Parts: []RoutingPart{{Target: "destination", Work: []Work{{URL: "http://target.test/item", Origin: "http://target.test", Site: "target.test"}}}}}}
	if _, err := s.CommitEffects(ctx, input); err != nil {
		s.Close()
		t.Fatal(err)
	}
	raw, closer, err := s.db.Get([]byte("format"))
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	format := string(raw)
	closer.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if format != "resident-spine-22" {
		t.Fatal("incompatible readers could reopen medium routing", format)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal("current reader cannot resume fenced routing", err)
	}
	defer s.Close()
	parts, err := s.RoutingParts(ctx, 0, 128)
	if err != nil || len(parts) != 1 || len(parts[0].Work) != 1 || parts[0].Work[0].URL != "http://target.test/item" {
		t.Fatal("routing changed across fenced restart", len(parts), err)
	}
	if _, err := s.CommitEffects(ctx, input); err != nil || s.view.Load().RoutingRecords != 1 {
		t.Fatal("replay changed fenced routing", s.view.Load().RoutingRecords, err)
	}
}
