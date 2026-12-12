package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
)

func TestPrimaryMigrationKeepsExcludedWorkForRestoration(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) { testPrimaryMigrationExcludedRestoration(t, strategy) })
	}
}

func testPrimaryMigrationExcludedRestoration(t *testing.T, strategy Strategy) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := trap.Default()
	options := ReadyQueueOptions{Key: root, Strategy: strategy, MaxPending: 32, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy, Traps: &settings}
	path := filepath.Join(root, "native")
	open := func() *PagedQueue {
		t.Helper()
		q, err := OpenSpineQueue(ctx, path, options, 4)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	defer func() { q.Close() }()
	page := frontier.PrimaryMigrationPage{Scanned: 2, Records: []frontier.ReplayPrimaryRecord{
		{ID: 41, TrapExcluded: true, Candidate: frontier.Candidate{Sequence: 41, State: "trap_parked", Request: message.FetcherRequest{URI: "https://excluded.test/parked", Depth: 7, Hops: 2}}},
		{ID: 42, TrapExcluded: true, Candidate: frontier.Candidate{Sequence: 42, State: "pending", Request: message.FetcherRequest{URI: "https://excluded.test/pending", Depth: 8, Hops: 2}}},
	}}
	if err := q.ImportPrimaryMigrationPage(ctx, "excluded-primary", page); err != nil {
		t.Fatal(err)
	}
	if err := q.ImportLegacyTrapDecisions(ctx, []frontier.TrapDecision{{Site: "excluded.test", Family: "legacy-family", Reason: "repeated_structure_and_discovery_with_low_novelty", At: time.Unix(10, 0), Sites: 3, Settings: settings}}); err != nil {
		t.Fatal(err)
	}
	if counts, err := q.Counts(); err != nil || counts["pending_and_active"] != 2 {
		t.Fatal("excluded pending work was lost during migration", counts, err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	q = open()
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-q.GetChannel():
		t.Fatal("excluded work executed", m.ID)
	case <-time.After(100 * time.Millisecond):
	}
	if err := q.SetTrapAllowed(ctx, "excluded.test"); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for n := 0; n < 2; n++ {
		select {
		case m := <-q.GetChannel():
			var request message.FetcherRequest
			if err := json.Unmarshal(m.Message, &request); err != nil {
				t.Fatal(err)
			}
			if seen[request.URI] || request.Hops != 2 || request.Depth < 7 || request.Depth > 8 {
				t.Fatal("restored traversal metadata changed", request)
			}
			seen[request.URI] = true
			if err := q.EndTransaction(m, true); err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("restored pending work did not wake")
		}
	}
	if counts, err := q.Counts(); err != nil || counts["pending_and_active"] != 0 {
		t.Fatal(counts, err)
	}
}

func TestPrimaryMigrationCompletedAnalyzedDeliveryDoesNotRefetch(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 4 << 20, ResidentHeads: true, Policy: policy}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	if err = q.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	sourceParams := frontier.StoreParams{Path: filepath.Join(root, "legacy")}
	legacy, err := frontier.OpenStore(sourceParams)
	if err != nil {
		t.Fatal(err)
	}
	if err = legacy.Admit(ctx, message.FetcherRequest{URI: "https://already-fetched.test/"}); err != nil {
		t.Fatal(err)
	}
	pending, _, err := legacy.Pending(ctx, "", 1)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	reserved, err := legacy.Reserve(ctx, pending[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = legacy.Published(reserved); err != nil {
		t.Fatal(err)
	}
	if err = legacy.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(sourceParams)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	response := message.FetcherResponse{FetcherRequest: reserved.Request, HTTPCode: 200, Success: true, Timestamp: 1}
	for n := 0; n < 2; n++ {
		if err = source.ReconcileOutcome(ctx, response); err != nil {
			t.Fatal(err)
		}
	}
	page, err := source.ReadPrimaryMigrationPage(ctx, "", 128)
	if err != nil || len(page.Records) != 1 || page.Records[0].Candidate.Terminal == 0 {
		t.Fatal(page, err)
	}
	if err = q.ImportPrimaryMigrationPage(ctx, "operation/dispatched", page); err != nil {
		t.Fatal(err)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: response}
	if handled, err := q.CommitAnalysis(ctx, "legacy-analyzed-delivery", analysis, nil, nil); err != nil || !handled {
		t.Fatal(handled, err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 0 {
		t.Fatalf("already analyzed legacy delivery remains fetchable: counts=%v err=%v", counts, err)
	}
}

func TestPrimaryMigrationNativeDurabilityReplayAndRecoveryMetadata(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 4 << 20, ResidentHeads: true, Policy: policy}
	path := filepath.Join(root, "native")
	q, err := OpenSpineQueue(ctx, path, options, 4)
	if err != nil {
		t.Fatal(err)
	}
	page := frontier.PrimaryMigrationPage{Scanned: 3, Cursor: "source-page"}
	for n, state := range []string{"pending", "dispatched", "completed"} {
		request := message.FetcherRequest{URI: []string{"https://one.test/", "https://two.test/", "https://done.test/"}[n], Depth: n + 2, Hops: 1, Attempt: 2, RequestID: "request", FrontierGeneration: "generation"}
		c := frontier.Candidate{Request: request, State: state, Sequence: int64(n + 1)}
		if state == "completed" {
			c.Terminal = 1
		}
		page.Records = append(page.Records, frontier.ReplayPrimaryRecord{ID: uint64(n + 10), Candidate: c})
	}
	for n := 0; n < 2; n++ {
		if err = q.ImportPrimaryMigrationPage(ctx, "operation/page", page); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 2 {
		t.Fatal(counts, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = OpenSpineQueue(ctx, path, options, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err = q.ImportPrimaryMigrationPage(ctx, "operation/page", page); err != nil {
		t.Fatal(err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for n := 0; n < 2; n++ {
		select {
		case m := <-q.GetChannel():
			var r message.FetcherRequest
			if err = json.Unmarshal(m.Message, &r); err != nil {
				t.Fatal(err)
			}
			if seen[r.URI] || r.Attempt != 2 || r.Hops != 1 || r.FrontierGeneration != "generation" || r.RequestID != "request" {
				t.Fatal("delivery metadata changed", r)
			}
			seen[r.URI] = true
			if r.URI == "https://one.test/" && r.Depth != 2 || r.URI == "https://two.test/" && r.Depth != 3 {
				t.Fatal(r)
			}
			if err = q.EndTransaction(m, true); err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing migrated work")
		}
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 0 || len(seen) != 2 {
		t.Fatal(counts, err)
	}
}

func TestPrimaryMigrationWaitingRetryTransitionsOnceAndKeepsDueTime(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}
	path := filepath.Join(root, "native")
	q, err := OpenSpineQueue(ctx, path, options, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if q != nil {
			q.Close()
		}
	}()
	page := frontier.PrimaryMigrationPage{Scanned: 2}
	for i, state := range []string{"retry_wait", "pending"} {
		page.Records = append(page.Records, frontier.ReplayPrimaryRecord{ID: uint64(10 + i), Candidate: frontier.Candidate{State: state, NextAttempt: 9000000000000000000, Repeated: true, Request: message.FetcherRequest{URI: fmt.Sprintf("http://retry-%d.test/page", i), Attempt: 2, RequestID: "old-request", FrontierGeneration: "old-generation", Depth: 4, Hops: 2}}})
	}
	for n := 0; n < 2; n++ {
		if err = q.ImportPrimaryMigrationPage(ctx, "retry-page", page); err != nil {
			t.Fatal(err)
		}
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = OpenSpineQueue(ctx, path, options, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.ImportPrimaryMigrationPage(ctx, "retry-page", page); err != nil {
		t.Fatal(err)
	}
	reader, err := q.OpenWorkExport(ctx, WorkExportCursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var work []Work
	for {
		rows, _, done, e := reader.Next(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		for _, row := range rows {
			work = append(work, row.Work)
		}
		if done {
			break
		}
	}
	if len(work) != 2 {
		t.Fatal("migration replay duplicated/lost retries", work)
	}
	for _, w := range work {
		var meta readyRequestMetadata
		if err = json.Unmarshal([]byte(w.Extra), &meta); err != nil {
			t.Fatal(err)
		}
		if !w.Retry || !w.Repeated || w.ReadyAt != 9000000000000000000 || w.Depth != 4 || w.Hops != 2 {
			t.Fatal("retry lost schedule or traversal", w)
		}
		if w.URL == "http://retry-0.test/page" {
			if meta.Attempt != 3 || meta.Generation != "" || w.RequestID == "old-request" || w.RequestID == "" {
				t.Fatal("waiting retry was not advanced exactly once", w, meta)
			}
		} else if meta.Attempt != 2 || meta.Generation != "old-generation" || w.RequestID != "old-request" {
			t.Fatal("already-promoted retry advanced twice", w, meta)
		}
	}
}

func TestPrimaryMigrationPreservesNumericProvenance(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	lifecycle := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour}
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Lifecycle: &lifecycle, NativeURLAccounting: true, NativeSourceRouting: true}
	q, e := OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 4)
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	ledger, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer ledger.Close()
	if e = q.BindReportProjection(ledger); e != nil {
		t.Fatal(e)
	}
	origins := []int64{9007199254740993, 42}
	states := []string{"pending", "reserved", "dispatched", "retry_wait", "trap_parked", "completed"}
	page := frontier.PrimaryMigrationPage{Scanned: len(states)}
	for n, state := range states {
		candidate := frontier.Candidate{State: state, Origins: origins, Repeated: true, Sequence: int64(n + 1), Request: message.FetcherRequest{URI: fmt.Sprintf("https://provenance-%d.test/", n)}, NextAttempt: time.Now().Add(time.Minute).UnixNano()}
		if state == "completed" {
			candidate.Terminal = time.Now().UnixNano()
		}
		page.Records = append(page.Records, frontier.ReplayPrimaryRecord{ID: uint64(n + 1), Candidate: candidate})
	}
	// The actual migration imports authoritative report receipts before
	// hydrating terminal URL identities.
	terminalURI := page.Records[len(page.Records)-1].Candidate.Request.URI
	terminalNode := q.ownerIndex("provenance-5.test")
	if _, e = q.backends[terminalNode].(*SpinePageBackend).Store.CommitEffects(ctx, NativeEffects{Identity: "legacy-terminal-receipt", AccountURLs: true, Edges: []report.URL{{URI: terminalURI}}}); e != nil {
		t.Fatal(e)
	}
	if e = q.ImportPrimaryMigrationPage(ctx, "numeric-provenance", page); e != nil {
		t.Fatal(e)
	}
	reader, e := q.OpenWorkExport(ctx, WorkExportCursor{})
	if e != nil {
		t.Fatal(e)
	}
	defer reader.Close()
	active := 0
	for {
		rows, _, done, e := reader.Next(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		for _, row := range rows {
			var metadata readyRequestMetadata
			if e = json.Unmarshal([]byte(row.Work.Extra), &metadata); e != nil || !reflect.DeepEqual(metadata.SourceOrigins, origins) {
				t.Fatal("active provenance changed", metadata, e)
			}
			active++
		}
		if done {
			break
		}
	}
	if active != 5 {
		t.Fatal("missing migrated active work", active)
	}
	terminal, e := q.OpenTerminalRestoreSnapshot(ctx, "")
	if e != nil {
		t.Fatal(e)
	}
	defer terminal.Close()
	observed := false
	for {
		page, e := terminal.NextPage(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		for _, row := range page.Rows {
			if row.Request.URI == "https://provenance-5.test/" {
				if !reflect.DeepEqual(row.Origins, origins) {
					store := q.backends[terminalNode].(*SpinePageBackend).Store
					view, ve := store.acquireView()
					if ve != nil {
						t.Fatal(ve)
					}
					raw, re := store.preparedURLValue(view, lifecycleRecordKey(terminalURI))
					view.reader.release()
					t.Fatal("terminal provenance changed", row.Origins, string(raw), re)
				}
				observed = true
			}
		}
		if page.Done {
			break
		}
	}
	if !observed {
		t.Fatal("missing terminal metadata")
	}
}
