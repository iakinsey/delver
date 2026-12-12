package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/config"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

type backlogTarget struct {
	DiscoveryTarget
	err           error
	calls         int
	requests      []message.FetcherRequest
	occupancy     int64
	completed     int64
	addedOverride *int
}

type backlogCounts func() (map[string]int64, error)

func (read backlogCounts) Counts() (map[string]int64, error) { return read() }

func (t *backlogTarget) Discover(_ context.Context, requests []message.FetcherRequest, _ bool) (int, error) {
	t.calls++
	if t.err != nil {
		return 0, t.err
	}
	t.requests = append(t.requests, requests...)
	if t.addedOverride != nil {
		return *t.addedOverride, nil
	}
	return len(requests), nil
}
func (t *backlogTarget) Counts() (map[string]int64, error) {
	return map[string]int64{"pending_and_active": t.occupancy, "completed": t.completed}, nil
}

func TestBacklogFailureDoesNotAcknowledgeSourceOrIgnoreCapacity(t *testing.T) {
	ctx := context.Background()
	params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "legacy")}
	source, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	requests := []message.FetcherRequest{{URI: "https://one.test/", Depth: 5, Hops: 2}, {URI: "https://two.test/", Origin: "https://one.test/"}}
	if err = source.StageDiscovery(ctx, "delivery", requests); err != nil {
		t.Fatal(err)
	}
	if err = source.Close(); err != nil {
		t.Fatal(err)
	}
	cold, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	target := &backlogTarget{DiscoveryTarget: testService(t), err: errors.New("injected durable destination failure")}
	cold.SetProtection(target.ProtectionPolicy())
	w := &Backlog{Source: cold, Target: target, Capacity: target, Limit: 4}
	if _, err = w.OnMessageContext(ctx, types.Message{}); err == nil {
		t.Fatal("missing destination error")
	}
	counts, _ := cold.Counts()
	if counts["deferred_discoveries"] != 2 {
		t.Fatal("acknowledged failed destination", counts)
	}
	target.err = nil
	target.occupancy = 4
	if _, err = w.OnMessageContext(ctx, types.Message{}); err != nil {
		t.Fatal(err)
	}
	if target.calls != 1 {
		t.Fatal("ignored capacity")
	}
	target.occupancy = 0
	if _, err = w.OnMessageContext(ctx, types.Message{}); err != nil {
		t.Fatal(err)
	}
	counts, _ = cold.Counts()
	if counts["deferred_discoveries"] != 0 {
		t.Fatal(counts)
	}
	if len(target.requests) != 2 || target.requests[0] != requests[0] || target.requests[1] != requests[1] {
		t.Fatal("wire metadata changed", target.requests)
	}
	if _, err = w.OnMessageContext(ctx, types.Message{}); err != nil {
		t.Fatal(err)
	}
	if target.calls != 2 {
		t.Fatal("replayed acknowledged source")
	}
}

type committedThenFailedTarget struct {
	DiscoveryTarget
	fail bool
}

func (t *committedThenFailedTarget) Discover(ctx context.Context, requests []message.FetcherRequest, explicit bool) (int, error) {
	n, e := t.DiscoveryTarget.Discover(ctx, requests, explicit)
	if e == nil && t.fail {
		t.fail = false
		return n, errors.New("injected failure after destination commit")
	}
	return n, e
}

func TestBacklogNativeReplayAndProtectionDoNotLoseOrDuplicateWork(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	params := frontier.StoreParams{Path: filepath.Join(root, "legacy")}
	old, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	requests := []message.FetcherRequest{{URI: "https://allowed.test/", Depth: 2, Hops: 1}, {URI: "https://blocked.test/"}}
	if err = old.StageDiscovery(ctx, "old-analysis", requests); err != nil {
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	cold, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer cold.Close()
	cold.SetProtection(policy)
	if _, err = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	cfg := config.LoadConfig()
	cfg.API.OperationsPath = filepath.Join(root, "state.json")
	cfg.HTTPClient.Protection = policy
	cfg.HTTPClient.RestrictedPurgeDepth = 0
	ledger, err := report.OpenForMaintenance(cfg.API.OperationsPath+".report.sqlite", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	raw, _ := json.Marshal(map[string]interface{}{"path": filepath.Join(root, "native"), "strategy": "host_diverse", "max_pending": 32, "history_bytes": 4 << 20})
	resource, err := openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	q := resource.(*next.PagedQueue)
	defer q.Close()
	target := &committedThenFailedTarget{DiscoveryTarget: q, fail: true}
	w := &Backlog{Source: cold, Target: target, Capacity: q, Limit: 32}
	if _, err = w.OnMessageContext(ctx, types.Message{}); err == nil {
		t.Fatal("missing injected postcommit failure")
	}
	counts, _ := cold.Counts()
	if counts["deferred_discoveries"] != 2 {
		t.Fatal("source acknowledged before durable handoff completed", counts)
	}
	if _, err = w.OnMessageContext(ctx, types.Message{}); err != nil {
		t.Fatal(err)
	}
	counts, _ = cold.Counts()
	if counts["deferred_discoveries"] != 0 {
		t.Fatal(counts)
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 1 {
		t.Fatal("replay duplicated work or enqueued blocked destination", counts, err)
	}
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	received := q.GetChannel()
	select {
	case m := <-received:
		var request message.FetcherRequest
		if err = json.Unmarshal(m.Message, &request); err != nil {
			t.Fatal(err)
		}
		if request.URI != requests[0].URI || request.Depth != 2 || request.Hops != 1 {
			t.Fatal(request)
		}
		if err = q.EndTransaction(m, true); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("native work was not delivered")
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 0 {
		t.Fatal(counts, err)
	}
}

func TestBacklogContinuesBoundedHandoffAboveMigrationTarget(t *testing.T) {
	ctx := context.Background()
	params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "legacy")}
	store, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	requests := []message.FetcherRequest{{URI: "http://old-one.test/"}, {URI: "http://old-two.test/"}, {URI: "http://old-three.test/"}, {URI: "http://old-four.test/"}}
	if err = store.StageDiscovery(ctx, "old-delivery", requests); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target := &backlogTarget{DiscoveryTarget: testService(t), occupancy: 10, completed: 20}
	source.SetProtection(target.ProtectionPolicy())
	w := &Backlog{Source: source, Target: target, Capacity: target, Limit: 4}
	step := func() {
		t.Helper()
		if _, err := w.OnMessageContext(ctx, types.Message{}); err != nil {
			t.Fatal(err)
		}
	}
	step()
	if target.calls != 0 {
		t.Fatal("spent historical completions at startup")
	}
	target.completed = 21
	step()
	if len(target.requests) != 1 {
		t.Fatal("new completion did not admit bounded legacy work", len(target.requests))
	}
	step()
	if len(target.requests) != 1 {
		t.Fatal("reused completion capacity")
	}
	target.completed = 19
	step()
	target.completed = 21
	step()
	if len(target.requests) != 1 {
		t.Fatal("retry counter decrease minted handoff capacity")
	}
	target.completed = 23
	target.err = errors.New("injected target commit failure")
	if _, err := w.OnMessageContext(ctx, types.Message{}); err == nil {
		t.Fatal("missing destination failure")
	}
	counts, _ := source.Counts()
	if counts["deferred_discoveries"] != 3 {
		t.Fatal("failed delivery acknowledged", counts)
	}
	target.err = nil
	step()
	if len(target.requests) != 3 {
		t.Fatal("lost unused completion capacity", len(target.requests))
	}
	counts, _ = source.Counts()
	if counts["deferred_discoveries"] != 1 {
		t.Fatal(counts)
	}
	// A new worker starts from the current completion counter. It cannot spend
	// the same completions again after an application restart.
	w = &Backlog{Source: source, Target: target, Capacity: target, Limit: 4}
	step()
	if len(target.requests) != 3 {
		t.Fatal("restart reused old completions")
	}
	target.completed = 24
	step()
	if len(target.requests) != 4 {
		t.Fatal("restart stranded old work", len(target.requests))
	}
	counts, _ = source.Counts()
	if counts["deferred_discoveries"] != 0 {
		t.Fatal(counts)
	}
}

func TestBacklogReplacementCreditsCannotAccumulateUnboundedBurst(t *testing.T) {
	ctx := context.Background()
	params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "legacy")}
	store, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	requests := make([]message.FetcherRequest, 260)
	for i := range requests {
		requests[i].URI = fmt.Sprintf("http://old.test/%d", i)
	}
	if err = store.StageDiscovery(ctx, "old-delivery", requests); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target := &backlogTarget{DiscoveryTarget: testService(t), occupancy: 1000, completed: 100}
	source.SetProtection(target.ProtectionPolicy())
	w := &Backlog{Source: source, Target: target, Capacity: target, Limit: 4}
	step := func() {
		t.Helper()
		if _, err := w.OnMessageContext(ctx, types.Message{}); err != nil {
			t.Fatal(err)
		}
	}
	step()
	target.completed = 999999
	step()
	if len(target.requests) != 128 {
		t.Fatal("unbounded completion burst", len(target.requests))
	}
	step()
	if len(target.requests) != 128 {
		t.Fatal("unbounded stored credits", len(target.requests))
	}
	target.completed++
	step()
	if len(target.requests) != 129 {
		t.Fatal("new completion not admitted", len(target.requests))
	}
	counts, _ := source.Counts()
	if counts["deferred_discoveries"] != 131 {
		t.Fatal(counts)
	}
}

func TestBacklogDuplicatesDoNotSpendReplacementCapacity(t *testing.T) {
	ctx := context.Background()
	params := frontier.StoreParams{Path: filepath.Join(t.TempDir(), "legacy")}
	store, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	requests := make([]message.FetcherRequest, 3)
	for i := range requests {
		requests[i].URI = fmt.Sprintf("http://retained.test/%d", i)
	}
	if err = store.StageDiscovery(ctx, "old-delivery", requests); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	none := 0
	target := &backlogTarget{DiscoveryTarget: testService(t), occupancy: 10, completed: 10, addedOverride: &none}
	source.SetProtection(target.ProtectionPolicy())
	w := &Backlog{Source: source, Target: target, Capacity: target, Limit: 4}
	step := func() {
		t.Helper()
		if _, e := w.OnMessageContext(ctx, types.Message{}); e != nil {
			t.Fatal(e)
		}
	}
	step() // Establish the completion baseline, without spending old completions.
	target.completed++
	step() // Already visited: destination commits no additional pending work.
	step() // Another duplicate must not wait for a further fetch completion.
	if target.calls != 2 || w.replacementCredits != 1 {
		t.Fatalf("duplicates spent capacity: calls=%d credits=%d", target.calls, w.replacementCredits)
	}
	target.addedOverride = nil
	step() // The same credit can admit exactly one genuinely eligible URL.
	if target.calls != 3 || w.replacementCredits != 0 {
		t.Fatalf("new work not charged: calls=%d credits=%d", target.calls, w.replacementCredits)
	}
	counts, err := source.Counts()
	if err != nil || counts["deferred_discoveries"] != 0 {
		t.Fatal(counts, err)
	}
}

func TestBacklogNativeBoundedPrefixLeavesUnadmittedTailDurable(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	cfg := config.LoadConfig()
	cfg.API.OperationsPath = filepath.Join(root, "state.json")
	cfg.HTTPClient.Protection = policy
	cfg.HTTPClient.RestrictedPurgeDepth = 0
	ledger, err := report.OpenForMaintenance(cfg.API.OperationsPath+".report.sqlite", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	nativeRoot := filepath.Join(root, "native")
	raw, _ := json.Marshal(map[string]interface{}{"path": nativeRoot, "strategy": "host_diverse", "max_pending": 32, "history_bytes": 4 << 20})
	resource, err := openNativeResource(ctx, raw, application.RuntimeDependencies{Reporter: ledger, Configuration: cfg})
	if err != nil {
		t.Fatal(err)
	}
	q := resource.(*next.PagedQueue)
	defer q.Close()
	if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: "http://already-pending.test/"}}, true); err != nil {
		t.Fatal(err)
	}
	var input []message.FetcherRequest
	var visits []string
	var edges []report.URL
	for i := 0; i < 118; i++ {
		uri := fmt.Sprintf("http://visited-prefix.test/%d", i)
		visits = append(visits, uri)
		edges = append(edges, report.URL{URI: uri})
		if i == 112 {
			input = append(input, message.FetcherRequest{URI: "http://new-one.test/"})
		}
		input = append(input, message.FetcherRequest{URI: uri})
	}
	input = append(input, message.FetcherRequest{URI: "http://new-two.test/"})
	layout, err := next.ReadLayout(filepath.Join(nativeRoot, "ownership.json"))
	if err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	_, err = sources[layout.Owner("visited-prefix.test")].Store.CommitEffects(ctx, next.NativeEffects{Identity: "visited-prefix-bootstrap", AccountURLs: true, Edges: edges, Visited: visits})
	if err != nil {
		t.Fatal(err)
	}
	params := frontier.StoreParams{Path: filepath.Join(root, "legacy")}
	store, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.StageDiscovery(ctx, "old-staged", input); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	source.SetProtection(policy)
	completed := int64(0)
	w := &Backlog{Source: source, Target: q, Limit: 1, Capacity: backlogCounts(func() (map[string]int64, error) {
		counts, e := q.Counts()
		counts["completed"] = completed
		return counts, e
	})}
	step := func() {
		t.Helper()
		if _, e := w.OnMessageContext(ctx, types.Message{}); e != nil {
			t.Fatal(e)
		}
	}
	step() // Establish the completion baseline while above the bulk-fill target.
	completed++
	step()
	remaining, err := source.DeferredCount(ctx)
	if err != nil || remaining != 1 {
		t.Fatal("processed prefix did not retain the unadmitted unique tail", remaining, err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 2 {
		t.Fatal("duplicates consumed admission or capacity was exceeded", counts, err)
	}
	step()
	remaining, err = source.DeferredCount(ctx)
	if err != nil || remaining != 1 {
		t.Fatal("reused spent replacement credit", remaining, err)
	}
	completed++
	step()
	remaining, err = source.DeferredCount(ctx)
	if err != nil || remaining != 0 {
		t.Fatal("unique tail was stranded", remaining, err)
	}
	counts, err = q.Counts()
	if err != nil || counts["pending_and_active"] != 3 {
		t.Fatal("unique work lost", counts, err)
	}
}
