package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeLifecycleAnalysisCommitsWithSourceAndPreservesLegacyReplay(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			path := filepath.Join(root, "native")
			options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Policy: policy}
			q, err := OpenSpineQueue(ctx, path, options, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if q != nil {
					q.Close()
				}
			}()
			ledger, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer ledger.Close()
			if err = q.BindReportProjection(ledger); err != nil {
				t.Fatal(err)
			}
			analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/", Depth: 4, Hops: 2}, HTTPCode: 200, Success: true, Timestamp: 100}}
			requests := []message.FetcherRequest{{URI: "http://child.test/", Origin: analysis.URI, Depth: 5, Hops: 3}}
			edges := []report.URL{{URI: requests[0].URI, Origin: analysis.URI}}
			if handled, err := q.CommitAnalysis(ctx, "legacy", analysis, requests, edges); err != nil || !handled {
				t.Fatal(handled, err)
			}
			before := q.routingDebt()
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			options.Lifecycle = &LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour, RevisitAfter: time.Hour}
			q, err = OpenSpineQueue(ctx, path, options, shards)
			if err != nil {
				t.Fatal(err)
			}
			if err = q.BindReportProjection(ledger); err != nil {
				t.Fatal(err)
			}
			if handled, err := q.CommitAnalysis(ctx, "legacy", analysis, requests, edges); err != nil || !handled {
				t.Fatal("legacy source replay changed input", handled, err)
			}
			if q.routingDebt() != before {
				t.Fatal("legacy replay duplicated routing obligations", before, q.routingDebt())
			}
			analysis.Timestamp = 200
			for _, backend := range q.backends {
				backend.(*SpinePageBackend).Store.clockNow = func() time.Time { return time.Unix(200, 0) }
			}
			for replay := 0; replay < 2; replay++ {
				if handled, err := q.CommitAnalysis(ctx, "current", analysis, requests, edges); err != nil || !handled {
					t.Fatal(handled, err)
				}
			}
			owner := q.ownerIndex("source.test")
			store := q.backends[owner].(*SpinePageBackend).Store
			due, err := store.TerminalMaintenance(ctx, 'r', time.Unix(10000, 0), 128)
			if err != nil || len(due) != 1 || due[0].CompletedAt != time.Unix(200, 0).UnixNano() || due[0].Work.Depth != 4 || due[0].Work.Hops != 2 {
				t.Fatal("analysis did not preserve terminal time/request", due, err)
			}
			analysis.Timestamp = 50
			if _, err = q.CommitAnalysis(ctx, "older-history", analysis, nil, nil); err != nil {
				t.Fatal(err)
			}
			after, err := store.TerminalMaintenance(ctx, 'r', time.Unix(10000, 0), 128)
			if err != nil || len(after) != 1 || after[0].Identity != due[0].Identity {
				t.Fatal("older analysis replaced current lifecycle", after, err)
			}
		})
	}
}

func TestNativeLifecycleNormalizesTerminalURLAndExposesUnavailableTimestamp(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &LifecyclePolicy{}, Policy: policy}
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://HOST.test:80/page#fragment"}, Timestamp: 100, ElapsedTimeMs: 123}}
	terminal, err := q.terminalObservation(ctx, analysis, false)
	if err != nil || terminal == nil || terminal.Work.URL != "http://host.test/page" || terminal.Work.Origin != "http://host.test" || terminal.At != time.Unix(100, 0).Add(123*time.Millisecond).UnixNano() {
		t.Fatal("terminal/report canonical identities differ", terminal, err)
	}
	analysis.Timestamp = 0
	if terminal, err = q.terminalObservation(ctx, analysis, false); err != nil || terminal == nil || !terminal.Unavailable || terminal.At != 0 || q.Performance()["native_lifecycle_unavailable_observations"] != 1 {
		t.Fatal("invented timestamp or hid missing coverage", terminal, err)
	}
}

func TestNativeLifecycleRejectsNegativeDurationInsteadOfSchedulingHistory(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &LifecyclePolicy{}, Policy: policy}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	observation, err := q.terminalObservation(ctx, message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://clock.test/"}, Timestamp: 100, ElapsedTimeMs: -1}}, false)
	if err != nil || observation == nil || !observation.Unavailable || observation.At != 0 || q.Performance()["native_lifecycle_unavailable_observations"] != 1 {
		t.Fatal(observation, err)
	}
}

func TestLifecyclePrimaryMigrationPreservesTerminalDeadlinesWithoutRefetch(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			path := filepath.Join(root, "native")
			settings := LifecyclePolicy{CompletedFor: time.Hour, FailedFor: 2 * time.Hour, DedupFor: 3 * time.Hour, RevisitAfter: time.Hour}
			options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &settings, Policy: policy}
			q, err := OpenSpineQueue(ctx, path, options, shards)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if q != nil {
					q.Close()
				}
			}()
			at := time.Unix(100, 0)
			page := frontier.PrimaryMigrationPage{Scanned: 5, Done: true}
			for n, state := range []string{"completed", "failed", "excluded", "dedup", "pending"} {
				terminal := at.UnixNano()
				if state == "pending" {
					terminal = 0
				}
				page.Records = append(page.Records, frontier.ReplayPrimaryRecord{ID: uint64(n + 1), Candidate: frontier.Candidate{State: state, Terminal: terminal, Sequence: int64(n + 1), Repeated: true, Request: message.FetcherRequest{URI: fmt.Sprintf("http://migration-%d.test/page", n), Depth: 4, Hops: 2}}})
			}
			// The owner protocol imports report receipts before primary rows.
			// Model that prerequisite rather than creating an incomplete clone.
			for n, row := range page.Records {
				uri := row.Candidate.Request.URI
				node := q.ownerIndex(fmt.Sprintf("migration-%d.test", n))
				if _, err = q.backends[node].(*SpinePageBackend).Store.CommitEffects(ctx, NativeEffects{Identity: fmt.Sprintf("legacy-known-%d", n), AccountURLs: true, Edges: []report.URL{{URI: uri}}}); err != nil {
					t.Fatal(err)
				}
			}
			for replay := 0; replay < 2; replay++ {
				if err = q.ImportPrimaryMigrationPage(ctx, "terminal-page", page); err != nil {
					t.Fatal(err)
				}
			}
			if counts, e := q.Counts(); e != nil || counts["pending_and_active"] != 1 {
				t.Fatal("migration refetched terminal URLs", counts, e)
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			q, err = OpenSpineQueue(ctx, path, options, shards)
			if err != nil {
				t.Fatal(err)
			}
			var revisit, details, dedup int
			for _, backend := range q.backends {
				store := backend.(*SpinePageBackend).Store
				for kind, count := range map[byte]*int{'r': &revisit, 'd': &details, 'u': &dedup} {
					due, e := store.TerminalMaintenance(ctx, kind, at.Add(4*time.Hour), 128)
					if e != nil {
						t.Fatal(e)
					}
					*count += len(due)
					for _, row := range due {
						if row.CompletedAt != at.UnixNano() {
							t.Fatal("migration refreshed deadline", row)
						}
						if kind == 'r' && (row.Work.Depth != 4 || row.Work.Hops != 2 || !row.Work.Repeated || row.Work.ID == 0) {
							t.Fatal("migration lost retained request", row)
						}
					}
				}
			}
			if revisit != 2 || details != 3 || dedup != 4 {
				t.Fatal("terminal state not preserved", revisit, details, dedup)
			}
		})
	}
}

func TestDiscoveryAndAnalysisUseSameCanonicalRequestIdentity(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Lifecycle: &LifecyclePolicy{}, Policy: policy}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	for _, uri := range []string{"http://HOST.test:80/page#fragment", "http://bücher.test:80/page"} {
		request := message.FetcherRequest{URI: uri, Depth: 3, Hops: 1}
		put, allowed, e := q.preparePageDiscovery(ctx, request, types.Message{})
		if e != nil || !allowed {
			t.Fatal(allowed, e)
		}
		terminal, e := q.terminalObservation(ctx, message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: request, Timestamp: 100}}, false)
		if e != nil || terminal == nil || terminal.Work.URL != put.work.URL || terminal.Work.Origin != put.work.Origin || terminal.Work.Site != put.work.Site {
			t.Fatal("discovery and analysis disagreed on identity", put.work, terminal, e)
		}
	}
}

func TestPermanentLifecycleRetainsSchedulingMetadataForLaterSettings(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Lifecycle: &LifecyclePolicy{}, NativeURLAccounting: true, NativeSourceRouting: true}
	path := filepath.Join(root, "native")
	q, e := OpenSpineQueue(ctx, path, options, 2)
	if e != nil {
		t.Fatal(e)
	}
	defer func() {
		if q != nil {
			q.Close()
		}
	}()
	at := time.Now()
	uri := "http://permanent.test/page"
	node := q.ownerIndex("permanent.test")
	store := q.backends[node].(*SpinePageBackend).Store
	work := Work{ID: 41, URL: uri, Origin: "http://permanent.test", Site: "permanent.test", Depth: 4, Hops: 2, Repeated: true, Extra: `{"source_origins":[9007199254740993,42]}`}
	if _, e = store.CommitEffects(ctx, NativeEffects{Identity: "live-permanent", AccountURLs: true, Record: &report.SavedRecord{Key: "attempt", URI: uri, Timestamp: at.Unix(), Status: 200, Outcome: "success"}, Terminal: &TerminalObservation{Work: work, At: at.UnixNano(), OwnerClock: true}}); e != nil {
		t.Fatal(e)
	}
	rows, e := store.TerminalMaintenance(ctx, 'd', at.Add(48*time.Hour), 128)
	if e != nil || len(rows) != 0 {
		t.Fatal("permanent details expired", len(rows), e)
	}
	view, e := store.acquireView()
	if e != nil {
		t.Fatal(e)
	}
	raw, e := store.preparedURLValue(view, lifecycleRecordKey(uri))
	view.reader.release()
	if e != nil || len(raw) == 0 {
		t.Fatal("permanent terminal work not retained", e)
	}
	var state terminalWorkState
	if e = json.Unmarshal(raw, &state); e != nil || state.Work.Extra != work.Extra || state.Work.Depth != 4 || state.DetailsUntil != 0 || state.DedupUntil != 0 {
		t.Fatal("permanent scheduling metadata changed", state, e)
	}
	if e = q.Close(); e != nil {
		t.Fatal(e)
	}
	q = nil
	options.Lifecycle = &LifecyclePolicy{RevisitAfter: time.Hour}
	q, e = OpenSpineQueue(ctx, path, options, 2)
	if e != nil {
		t.Fatal(e)
	}
	store = q.backends[node].(*SpinePageBackend).Store
	for {
		_, done, e := store.ReconcileLifecyclePolicy(ctx, 128)
		if e != nil {
			t.Fatal(e)
		}
		if done {
			break
		}
	}
	due, e := store.TerminalMaintenance(ctx, 'r', at.Add(2*time.Hour), 128)
	if e != nil || len(due) != 1 || due[0].Work.Depth != 4 || due[0].Work.Hops != 2 || !due[0].Work.Repeated || due[0].Work.Extra != work.Extra || due[0].CompletedAt != at.UnixNano() {
		t.Fatal("later revisit lost retained work", due, e)
	}
}
