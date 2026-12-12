package application

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
)

type protectionCleanupObserver struct {
	mu      sync.Mutex
	matches [][]bool
	urls    []string
	fail    *atomic.Bool
}

func (*protectionCleanupObserver) SetProtection(*protection.Policy) {}
func (p *protectionCleanupObserver) PurgeMatching(ctx context.Context, match func(string) bool) error {
	seen := make([]bool, len(p.urls))
	for n, uri := range p.urls {
		seen[n] = match(uri)
	}
	p.mu.Lock()
	p.matches = append(p.matches, seen)
	p.mu.Unlock()
	if p.fail != nil && p.fail.Load() {
		return fmt.Errorf("synthetic shared cleanup failure")
	}
	return ctx.Err()
}
func (*protectionCleanupObserver) VerifyNoMatches(ctx context.Context, _ func(string) bool) error {
	return ctx.Err()
}

func TestStoredAssessmentSharesCleanupAndPreservesIncidentTargets(t *testing.T) {
	for depth := 0; depth <= 3; depth++ {
		t.Run(fmt.Sprintf("depth-%d", depth), func(t *testing.T) {
			w, cid, rid := maintenanceFixture(t)
			d := w.records[cid].Runs[0].Definition
			d.RetainTextContent = true
			d.RestrictedPurgeDepth = depth
			root := w.runRoot(cid, rid)
			app, e := CompileCrawl(root, rid, d)
			require.NoError(t, e)
			observer := &protectionCleanupObserver{urls: []string{"http://bad-0.test/", "http://bad-1.test/", "http://bad-2.test/"}}
			const kind = "protection_cleanup_batch_observer"
			RegisterResource(kind, func(json.RawMessage) (interface{}, error) { return observer, nil }, ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }}, ContentMetadataOnly)
			defer RegisterResource(kind, nil, ContentMetadataOnly)
			app.Resources = append(app.Resources, config.Resource{Name: "cleanup-observer", Type: kind, Parameters: json.RawMessage(`{}`)})
			w.mu.Lock()
			w.records[cid].Definition = d
			w.records[cid].Runs[0].Definition = d
			w.records[cid].Runs[0].Expert = &app
			require.NoError(t, w.saveLocked())
			run := w.records[cid].Runs[0]
			w.mu.Unlock()
			ledger, e := report.Open(savedRunReportPath(root, run), false)
			require.NoError(t, e)
			var edges []report.URL
			for n, uri := range observer.urls {
				previous := uri
				for hop := 1; hop <= 3; hop++ {
					ref := fmt.Sprintf("http://ref-%d-%d.test/", n, hop)
					edges = append(edges, report.URL{URI: previous, Origin: ref})
					previous = ref
				}
			}
			edges = append(edges, report.URL{URI: observer.urls[1], Origin: observer.urls[0]}, report.URL{URI: "http://good.test/outgoing", Origin: observer.urls[0]})
			require.NoError(t, ledger.Discover(context.Background(), edges))
			expected := map[string][]protection.Target{}
			revisions := map[string]int64{}
			for _, uri := range observer.urls {
				targets, revision, _, e := ledger.IncomingSites(context.Background(), uri, depth)
				require.NoError(t, e)
				revisions[uri] = revision
				for _, v := range targets {
					reason := "detected_site"
					if v.Distance > 0 {
						reason = "incoming_link_depth"
					}
					expected[uri] = append(expected[uri], protection.Target{Site: v.Site, Distance: v.Distance, Reason: reason})
				}
			}
			require.NoError(t, ledger.Close())
			path, e := resultPath(run, root)
			require.NoError(t, e)
			var stored bytes.Buffer
			unchanged := map[string][]byte{}
			for n := 0; n < 260; n++ {
				uri, text := fmt.Sprintf("http://good.test/%d", n), "ordinary synthetic text retained in history"
				for k, at := range []int{0, 129, 259} {
					if n == at {
						uri, text = observer.urls[k], "synthetic block indicator"
					}
				}
				c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprint(n))}, EffectiveURI: uri, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"text": text, "ngram": []string{"ordinary synthetic"}, "title": "Fixture"}}
				m, e := types.NewMessage(c, types.CompositeAnalysisType)
				require.NoError(t, e)
				raw, e := json.Marshal(m)
				require.NoError(t, e)
				stored.Write(raw)
				stored.WriteByte('\n')
				if strings.HasPrefix(uri, "http://good.test/") {
					unchanged[m.ID] = raw
				}
			}
			require.NoError(t, os.WriteFile(path, stored.Bytes(), 0600))
			rule := protection.Rule{ID: "batch-rule", Name: "Synthetic", Enabled: true, Phrases: []string{"synthetic block indicator"}}
			require.NoError(t, w.protection.Update(w.protection.Configuration().Revision, nil, []protection.Rule{rule}))
			workspaceCall(t, w, "protection_reassess", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "batch-review", "review_depth": 0})
			op := waitMaintenance(t, w, cid, "batch-review")
			require.EqualValues(t, 3, op["maintenance"].(map[string]interface{})["blocked"])
			observer.mu.Lock()
			passes := append([][]bool(nil), observer.matches...)
			observer.mu.Unlock()
			require.Equal(t, [][]bool{{true, true, true}}, passes, "all independently detected sites must share one physical cleanup pass")
			state := w.protection.Snapshot()
			require.Len(t, state.Incidents, 3)
			for _, incident := range state.Incidents {
				require.Equal(t, "completed", incident.State, incident.Error)
				require.Equal(t, "batch-rule", incident.RuleID)
				require.Equal(t, depth, incident.Depth)
				require.Equal(t, revisions[incident.URL], incident.Revision)
				require.ElementsMatch(t, expected[incident.URL], incident.Targets, "a shared scan must not merge reporting or propagation evidence")
			}
			data, e := os.ReadFile(path)
			require.NoError(t, e)
			remaining := bytes.Split(bytes.TrimSpace(data), []byte{'\n'})
			require.Len(t, remaining, 257)
			for _, raw := range remaining {
				var m types.Message
				require.NoError(t, json.Unmarshal(raw, &m))
				require.Equal(t, unchanged[m.ID], raw, "unrelated text, n-grams and metadata must remain unchanged")
			}
			require.NoError(t, w.protection.Check("http://good.test/outgoing"))
		})
	}
}

func TestProtectionAssessmentHoldStopsAndJoinsPhysicalCleanup(t *testing.T) {
	w := &Workspace{ctx: context.Background()}
	physical, finish, ok := w.startProtectionCleanup()
	require.True(t, ok)
	_, _, ok = w.startProtectionCleanup()
	require.False(t, ok, "physical cleanup must never overlap")
	type result struct {
		release func()
		err     error
	}
	acquired := make(chan result, 1)
	go func() {
		release, err := w.holdProtectionCleanup(context.Background())
		acquired <- result{release, err}
	}()
	select {
	case <-physical.Done():
	case <-time.After(time.Second):
		t.Fatal("assessment did not interrupt physical cleanup")
	}
	select {
	case <-acquired:
		t.Fatal("assessment started before the physical writer released its files")
	default:
	}
	finish()
	finish() // Completion and hold release are safe during cancellation races.
	var hold result
	select {
	case hold = <-acquired:
	case <-time.After(time.Second):
		t.Fatal("assessment did not acquire its cleanup hold")
	}
	require.NoError(t, hold.err)
	_, _, ok = w.startProtectionCleanup()
	require.False(t, ok)
	second, e := w.holdProtectionCleanup(context.Background())
	require.NoError(t, e)
	hold.release()
	hold.release()
	_, _, ok = w.startProtectionCleanup()
	require.False(t, ok, "a second assessment still owns its hold")
	second()
	_, finish, ok = w.startProtectionCleanup()
	require.True(t, ok)
	finish()
}

func TestCancelledProtectionAssessmentDoesNotLeakCleanupHold(t *testing.T) {
	w := &Workspace{ctx: context.Background()}
	physical, finish, ok := w.startProtectionCleanup()
	require.True(t, ok)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	release, e := w.holdProtectionCleanup(ctx)
	require.ErrorIs(t, e, context.Canceled)
	require.Nil(t, release)
	select {
	case <-physical.Done():
	case <-time.After(time.Second):
		t.Fatal("cancelled assessment left physical cleanup running")
	}
	_, _, ok = w.startProtectionCleanup()
	require.False(t, ok, "the cancelled physical pass must still be joined")
	finish()
	_, finish, ok = w.startProtectionCleanup()
	require.True(t, ok)
	finish()
}

func TestSharedCleanupFailureAndSingleRetryCoverAllMembers(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	var fail atomic.Bool
	fail.Store(true)
	observer := &protectionCleanupObserver{urls: []string{"http://one.test/", "http://two.test/", "http://three.test/"}, fail: &fail}
	const kind = "protection_cleanup_retry_observer"
	RegisterResource(kind, func(json.RawMessage) (interface{}, error) { return observer, nil }, ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }}, ContentMetadataOnly)
	defer RegisterResource(kind, nil, ContentMetadataOnly)
	app, e := CompileCrawl(w.runRoot(cid, rid), rid, w.records[cid].Definition)
	require.NoError(t, e)
	app.Resources = append(app.Resources, config.Resource{Name: "observer", Type: kind, Parameters: json.RawMessage(`{}`)})
	w.mu.Lock()
	w.records[cid].Runs[0].Expert = &app
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	release, e := w.holdProtectionCleanup(context.Background())
	require.NoError(t, e)
	var ids []string
	for _, uri := range observer.urls {
		i, e := w.protection.Trigger(uri, "synthetic", cid, rid, 0)
		require.ErrorIs(t, e, protection.ErrBlocked)
		ids = append(ids, i.ID)
	}
	release()
	allState := func(expected string) bool {
		for _, id := range ids {
			i, e := w.protection.PrivateIncident(id)
			if e != nil || i.State != expected {
				return false
			}
		}
		return true
	}
	require.Eventually(t, func() bool { return allState("failed") }, 8*time.Second, 10*time.Millisecond)
	var targets [][]protection.Target
	for _, id := range ids {
		i, e := w.protection.PrivateIncident(id)
		require.NoError(t, e)
		require.Contains(t, i.Error, "synthetic shared cleanup failure")
		require.Equal(t, ids[0], i.Progress["cleanup_leader"])
		targets = append(targets, i.Targets)
	}
	fail.Store(false)
	raw, e := json.Marshal(map[string]string{"action": "retry", "id": ids[1]})
	require.NoError(t, e)
	_, e = w.HandleWorkspace(context.Background(), "protection", raw)
	require.NoError(t, e)
	require.Eventually(t, func() bool { return allState("completed") }, 8*time.Second, 10*time.Millisecond)
	observer.mu.Lock()
	passes := append([][]bool(nil), observer.matches...)
	observer.mu.Unlock()
	require.Equal(t, [][]bool{{true, true, true}, {true, true, true}}, passes)
	for n, id := range ids {
		i, e := w.protection.PrivateIncident(id)
		require.NoError(t, e)
		require.Equal(t, targets[n], i.Targets)
		require.ErrorIs(t, w.protection.Check(observer.urls[n]), protection.ErrBlocked)
	}
}

func TestChangedProtectionRevisionRequeuesCapturedCleanup(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	release, err := w.holdProtectionCleanup(context.Background())
	require.NoError(t, err)
	defer release()
	incident, err := w.protection.Trigger("http://captured.test/", "synthetic", cid, rid, 0)
	require.ErrorIs(t, err, protection.ErrBlocked)
	incident.Progress["targets"] = "captured"
	incident.Progress["destination"] = "purging"
	require.NoError(t, w.protection.SetIncident(incident))
	w.recordProtectionCleanupError([]protection.Incident{incident}, fmt.Errorf("rewrite fence: %w", protection.ErrChanged))
	queued, err := w.protection.PrivateIncident(incident.ID)
	require.NoError(t, err)
	require.Equal(t, "pending", queued.State)
	require.Empty(t, queued.Error)
	require.Equal(t, incident.Targets, queued.Targets)
	require.Equal(t, "captured", queued.Progress["targets"])
	require.Equal(t, "purging", queued.Progress["destination"])
	w.recordProtectionCleanupError([]protection.Incident{queued}, fmt.Errorf("synthetic storage failure"))
	failed, err := w.protection.PrivateIncident(incident.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", failed.State)
	require.Contains(t, failed.Error, "synthetic storage failure")
}

func TestReassessmentChecksFailedRecordURLAndTitleWithoutInventingBodyCoverage(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	run := w.records[cid].Runs[0]
	path, e := resultPath(run, w.runRoot(cid, rid))
	require.NoError(t, e)
	rule := protection.Rule{ID: "metadata-fixture", Enabled: true, Phrases: []string{"synthetic block indicator"}}
	require.NoError(t, w.protection.Update(w.protection.Configuration().Revision, nil, []protection.Rule{rule}))
	uris := []string{"http://failed-url.test/synthetic%20block%20indicator", "http://failed-title.test/", "http://ordinary-failure.test/"}
	var stored bytes.Buffer
	for n, uri := range uris {
		features := map[string]interface{}{}
		if n == 1 {
			features["title"] = "synthetic block indicator"
		}
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri, RequestID: types.UUID(fmt.Sprint(n))}, Success: false, HTTPCode: 503}, Features: features}
		m, e := types.NewMessage(c, types.CompositeAnalysisType)
		require.NoError(t, e)
		raw, e := json.Marshal(m)
		require.NoError(t, e)
		stored.Write(raw)
		stored.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, stored.Bytes(), 0600))
	workspaceCall(t, w, "protection_reassess", map[string]interface{}{"crawl_id": cid, "run_id": rid, "revision": 1, "id": "metadata-review"})
	op := waitMaintenance(t, w, cid, "metadata-review")
	progress := op["maintenance"].(map[string]interface{})
	require.EqualValues(t, 2, progress["blocked"])
	require.EqualValues(t, 3, progress["unavailable"], "missing bodies must remain unavailable even when URL/title indicators are evaluable")
	require.ErrorIs(t, w.protection.Check(uris[0]), protection.ErrBlocked)
	require.ErrorIs(t, w.protection.Check(uris[1]), protection.ErrBlocked)
	require.NoError(t, w.protection.Check(uris[2]))
}

type restartableCleanupObserver struct {
	*protectionCleanupObserver
	blocked *atomic.Bool
	entered chan struct{}
	once    sync.Once
}

func (p *restartableCleanupObserver) PurgeMatching(ctx context.Context, match func(string) bool) error {
	if err := p.protectionCleanupObserver.PurgeMatching(ctx, match); err != nil {
		return err
	}
	if p.blocked.Load() {
		p.once.Do(func() { close(p.entered) })
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func TestSharedCleanupRestartKeepsIdentitiesAndCapturedTargets(t *testing.T) {
	w, cid, rid := maintenanceFixture(t)
	options := w.options
	var blocked atomic.Bool
	blocked.Store(true)
	observer := &restartableCleanupObserver{protectionCleanupObserver: &protectionCleanupObserver{urls: []string{"http://one.test/", "http://two.test/", "http://three.test/"}}, blocked: &blocked, entered: make(chan struct{})}
	const kind = "protection_cleanup_restart_observer"
	RegisterResource(kind, func(json.RawMessage) (interface{}, error) { return observer, nil }, ProtectionSupport{ConcurrentCleanup: true, Configuration: func(raw json.RawMessage, _ func(string) bool) (json.RawMessage, error) { return raw, nil }}, ContentMetadataOnly)
	defer RegisterResource(kind, nil, ContentMetadataOnly)
	app, e := CompileCrawl(w.runRoot(cid, rid), rid, w.records[cid].Definition)
	require.NoError(t, e)
	app.Resources = append(app.Resources, config.Resource{Name: "observer", Type: kind, Parameters: json.RawMessage(`{}`)})
	w.mu.Lock()
	w.records[cid].Runs[0].Expert = &app
	require.NoError(t, w.saveLocked())
	w.mu.Unlock()
	release, e := w.holdProtectionCleanup(context.Background())
	require.NoError(t, e)
	var ids []string
	for _, uri := range observer.urls {
		i, e := w.protection.Trigger(uri, "synthetic", cid, rid, 0)
		require.ErrorIs(t, e, protection.ErrBlocked)
		ids = append(ids, i.ID)
	}
	release()
	select {
	case <-observer.entered:
	case <-time.After(8 * time.Second):
		t.Fatal("shared cleanup did not start")
	}
	var captured []protection.Incident
	for _, id := range ids {
		i, e := w.protection.PrivateIncident(id)
		require.NoError(t, e)
		require.Equal(t, "captured", i.Progress["targets"])
		captured = append(captured, i)
	}
	require.NoError(t, w.Close())
	blocked.Store(false)
	reopened, e := NewWorkspace(context.Background(), options)
	require.NoError(t, e)
	defer reopened.Close()
	require.Eventually(t, func() bool {
		for _, id := range ids {
			i, e := reopened.protection.PrivateIncident(id)
			if e != nil || i.State != "completed" {
				return false
			}
		}
		return true
	}, 8*time.Second, 10*time.Millisecond)
	for n, id := range ids {
		i, e := reopened.protection.PrivateIncident(id)
		require.NoError(t, e)
		require.Equal(t, captured[n].Targets, i.Targets)
		require.Equal(t, captured[n].Revision, i.Revision)
		require.Equal(t, captured[n].RuleID, i.RuleID)
	}
	reopened.mu.Lock()
	require.Len(t, reopened.records[cid].Runs, 1)
	require.Equal(t, rid, reopened.records[cid].Runs[0].ID)
	reopened.mu.Unlock()
	observer.mu.Lock()
	passes := append([][]bool(nil), observer.matches...)
	observer.mu.Unlock()
	require.Equal(t, [][]bool{{true, true, true}, {true, true, true}}, passes)
}
