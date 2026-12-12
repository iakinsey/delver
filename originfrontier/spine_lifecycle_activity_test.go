package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestLifecycleActivitySurvivesFetchCompletionUntilAnalysisCommits(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		for _, alias := range []bool{false, true} {
			t.Run(fmt.Sprintf("unavailable=%t/alias=%t", unavailable, alias), func(t *testing.T) { testLifecycleAnalysisActivity(t, unavailable, alias) })
		}
	}
}
func testLifecycleAnalysisActivity(t *testing.T, unavailable, alias bool) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	settings := LifecyclePolicy{RevisitAfter: time.Hour}
	if err = s.ConfigureLifecycle(ctx, settings); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://activity.test/page", Origin: "http://activity.test", Site: "activity.test"}
	if alias {
		work.URL = "http://ACTIVITY.test:80/page"
		work.Origin = "http://ACTIVITY.test:80"
	}
	pages, err := s.Append(ctx, "source", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Append(ctx, "source", []Work{work}); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		got, e := s.HasLifecycleActivity(ctx, work.URL)
		if e != nil || got != want {
			t.Fatal(got, want, e)
		}
	}
	check(true)
	response := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: "request"}, HTTPCode: 200, Success: true, Timestamp: 100}
	out, err := types.NewMessage(response, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	b := &SpinePageBackend{Store: s}
	for replay := 0; replay < 2; replay++ {
		if err = b.SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.Complete(ctx, pages[0].Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	check(true)
	work.RequestID = "request"
	canonical, _, err := report.Normalize(work.URL)
	if err != nil {
		t.Fatal(err)
	}
	terminalWork := work
	terminalWork.URL = canonical
	parsed, err := url.Parse(canonical)
	if err != nil {
		t.Fatal(err)
	}
	terminalWork.Origin = parsed.Scheme + "://" + parsed.Host
	effect := NativeEffects{Identity: "analysis", Record: &report.SavedRecord{Key: "analysis", URI: canonical, Outcome: "success", Timestamp: 100}, Terminal: &TerminalObservation{Work: terminalWork, At: time.Unix(100, 0).UnixNano()}}
	if unavailable {
		effect.Terminal.At = 0
		effect.Terminal.Unavailable = true
	}
	for replay := 0; replay < 2; replay++ {
		if _, err = s.CommitEffects(ctx, effect); err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	if unavailable {
		if due, e := s.TerminalMaintenance(ctx, 'r', time.Unix(10000, 0), 128); e != nil || len(due) > 0 {
			t.Fatal("unavailable clock created a future visit", due, e)
		}
	}
	if got, e := s.HasLifecycleActivity(ctx, "http://unrelated.test/"); e != nil || got {
		t.Fatal(got, e)
	}
}

func TestLifecycleActivityPurgeRemovesPendingAndAnalysisReferences(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{}); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://activity.test/page", Origin: "http://activity.test", Site: "activity.test"}
	other := Work{URL: "http://other.test/page", Origin: "http://other.test", Site: "other.test"}
	pages, err := s.Append(ctx, "source", []Work{work, other})
	if err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: "request"}, Timestamp: 100}
	out, err := types.NewMessage(response, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	match := func(uri string) bool { return uri == work.URL }
	if err = s.cleanLifecycleMetadata(ctx, match, false); err == nil {
		t.Fatal("verification missed activity records")
	}
	if err = s.cleanLifecycleMetadata(ctx, match, true); err != nil {
		t.Fatal(err)
	}
	if err = s.cleanLifecycleMetadata(ctx, match, false); err != nil {
		t.Fatal(err)
	}
	if yes, e := s.HasLifecycleActivity(ctx, work.URL); e != nil || yes {
		t.Fatal("purged activity remains", yes, e)
	}
	if yes, e := s.HasLifecycleActivity(ctx, other.URL); e != nil || !yes {
		t.Fatal("unrelated activity removed", yes, e)
	}
}

func TestLifecycleActivityMigrationResumesAcrossDeletedPageCursor(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	work := []Work{{URL: "http://old.test/a", Origin: "http://old.test", Site: "old.test"}, {URL: "http://old.test/b", Origin: "http://old.test", Site: "old.test"}}
	pages, err := s.Append(ctx, "legacy", work)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{}); err != nil {
		t.Fatal(err)
	}
	scanned, done, err := s.ReconcileLifecycleActivity(ctx, 1)
	if err != nil || scanned != 1 || done {
		t.Fatal(scanned, done, err)
	}
	if yes, e := s.HasLifecycleActivity(ctx, work[0].URL); e != nil || !yes {
		t.Fatal(yes, e)
	}
	if err = s.Complete(ctx, pages[0].Sequence, []int{0, 1}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	scanned, done, err = s.ReconcileLifecycleActivity(ctx, 1)
	if err != nil || scanned != 0 || !done {
		t.Fatal(scanned, done, err)
	}
	for _, w := range work {
		if yes, e := s.HasLifecycleActivity(ctx, w.URL); e != nil || yes {
			t.Fatal("migration resurrected completed work", yes, e)
		}
	}
}

func TestLifecycleActivityBackfillCannotRecreateCompletedAnalysis(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	s, err := OpenSpineStore(filepath.Join(root, "native"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	work := Work{URL: "http://handoff.test/", Origin: "http://handoff.test", Site: "handoff.test", RequestID: "old-request"}
	pages, err := s.Append(ctx, "legacy", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ConfigureLifecycle(ctx, LifecyclePolicy{}); err != nil {
		t.Fatal(err)
	}
	response := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: work.URL, RequestID: types.UUID(work.RequestID)}, Timestamp: 100}
	out, err := types.NewMessage(response, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{out}); err != nil {
		t.Fatal(err)
	}
	if err = s.finishLegacyAnalysisActivity(ctx, work); err != nil {
		t.Fatal(err)
	}
	if _, done, e := s.ReconcileLifecycleActivity(ctx, 128); e != nil || !done {
		t.Fatal(done, e)
	}
	if err = s.Complete(ctx, pages[0].Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	if active, e := s.HasLifecycleActivity(ctx, work.URL); e != nil || active {
		t.Fatal("backfill recreated completed analysis", active, e)
	}
	if n, e := s.RetireLifecycleActivityProofs(ctx); e != nil || n != 1 {
		t.Fatal("replay proof not retired", n, e)
	}
	if n, e := s.RetireLifecycleActivityProofs(ctx); e != nil || n != 0 {
		t.Fatal("empty proof retirement loop", n, e)
	}
}

func TestLifecycleAnalysisPreservesRepeatedProvenanceWithoutWorkerMessageChanges(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	settings := LifecyclePolicy{RevisitAfter: time.Hour}
	if err = s.ConfigureLifecycle(ctx, settings); err != nil {
		t.Fatal(err)
	}
	work := Work{URL: "http://provenance.test/page", Origin: "http://provenance.test", Site: "provenance.test", Repeated: true, Extra: `{"source_origins":[7,13]}`}
	pages, err := s.Append(ctx, "source", []Work{work})
	if err != nil {
		t.Fatal(err)
	}
	request := message.FetcherRequest{URI: work.URL, RequestID: "original"}
	response := message.FetcherResponse{FetcherRequest: request, HTTPCode: 200, Success: true, Timestamp: 100}
	output, err := types.NewMessage(response, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	if err = s.Complete(ctx, pages[0].Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	// The unchanged analysis message contains no repeat-class or numeric source
	// IDs. They must come from the durable unfinished-analysis token.
	terminal := Work{URL: work.URL, Origin: work.Origin, Site: work.Site, RequestID: "original"}
	effect := NativeEffects{Identity: "analysis", Record: &report.SavedRecord{Key: "analysis", URI: work.URL, Outcome: "success"}, Terminal: &TerminalObservation{Work: terminal, At: time.Unix(100, 0).UnixNano()}}
	if _, err = s.CommitEffects(ctx, effect); err != nil {
		t.Fatal(err)
	}
	due, err := s.TerminalMaintenance(ctx, 'r', time.Unix(10000, 0), 128)
	if err != nil || len(due) != 1 || !due[0].Work.Repeated {
		t.Fatal("analysis lost repeated classification", due, err)
	}
	var metadata readyRequestMetadata
	if err = json.Unmarshal([]byte(due[0].Work.Extra), &metadata); err != nil || !reflect.DeepEqual(metadata.SourceOrigins, []int64{7, 13}) {
		t.Fatal("analysis lost provenance", metadata, err)
	}
	scheduled, err := s.ScheduleTerminalRevisit(ctx, due[0], time.Unix(10000, 0))
	if err != nil || !scheduled {
		t.Fatal(scheduled, err)
	}
	reader, err := s.acquireView()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.reader.release()
	found := false
	it := reader.Pages.Root().Iterator()
	for {
		_, value, ok := it.Next()
		if !ok {
			break
		}
		page := value.(SpinePage)
		if pageSlotDone(page.Completed, 0) {
			continue
		}
		frame, e := s.Frame(ctx, page.Sequence)
		if e != nil {
			t.Fatal(e)
		}
		for _, w := range frame.Work {
			if w.URL == work.URL {
				found = true
				metadata = readyRequestMetadata{}
				e = json.Unmarshal([]byte(w.Extra), &metadata)
				if e != nil || !w.Repeated || !reflect.DeepEqual(metadata.SourceOrigins, []int64{7, 13}) {
					t.Fatal("revisit lost scheduling facts", w, e)
				}
			}
		}
	}
	if !found {
		t.Fatal("revisit missing")
	}
}
