package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/config"
	"os"
	"path/filepath"
	"strings"
	"testing"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"github.com/iakinsey/delver/worker/extractor"
	"time"
)

func TestAnalysisCompletionAcknowledgesDuplicateAfterBodyDeletion(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	native, e := next.OpenSpineQueue(ctx, filepath.Join(root, "native"), next.ReadyQueueOptions{Key: root, Strategy: next.BreadthFirst, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy}, 1)
	if e != nil {
		t.Fatal(e)
	}
	defer native.Close()
	ledger, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer ledger.Close()
	if e = native.BindReportProjection(ledger); e != nil {
		t.Fatal(e)
	}
	discovery := &Discovery{Service: native, Scope: "open_web"}
	store := objectstore.NewFilesystemObjectStore(objectstore.FilesystemObjectStoreParams{Path: filepath.Join(root, "objects")})
	key := types.NewV4()
	if _, e = store.Put(key, strings.NewReader("<html><title>Harmless fixture</title></html>")); e != nil {
		t.Fatal(e)
	}
	m, _ := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/", RequestID: types.NewV4()}, StoreKey: key, Success: true, HTTPCode: 200}, types.FetcherResponseType)
	input := queue.NewFileQueue(queue.FileQueueParams{Name: "fetched", Path: filepath.Join(root, "queue"), DlqPath: filepath.Join(root, "failed"), MaxPollDelayMs: 1, MaxAttempts: 3, Reset: true})
	for n := 0; n < 2; n++ {
		if e = input.Put(m, 0); e != nil {
			t.Fatal(e)
		}
	}
	if e = input.Start(); e != nil {
		t.Fatal(e)
	}
	defer input.Stop()
	sink, e := worker.NewJSONLWorker(worker.JSONLParams{Path: filepath.Join(root, "results.jsonl")})
	if e != nil {
		t.Fatal(e)
	}
	discoveries := 0
	processor := &AnalysisSink{Extraction: extractor.NewCompositeExtractorWorker(extractor.CompositeArgs{ObjectStore: store, Enabled: []string{"title"}}), Discovery: analysisTestWorker{call: func(m types.Message) (interface{}, error) { discoveries++; return discovery.OnMessage(m) }}, Sink: sink, Policy: policy, Completions: native, CompletionScope: strings.Repeat("a", 64)}
	defer processor.OnComplete()
	get := func() types.Message {
		select {
		case m := <-input.GetChannel():
			return m
		case <-time.After(time.Second):
			t.Fatal("delivery missing")
			return types.Message{}
		}
	}
	first := get()
	if _, e = processor.OnMessage(first); e != nil {
		t.Fatal(e)
	}
	if e = input.EndTransaction(first, true); e != nil {
		t.Fatal(e)
	}
	if e = processor.OnCommit(first); e != nil {
		t.Fatal(e)
	}
	second := get()
	if first.ID != second.ID || first.DeliveryID == second.DeliveryID {
		t.Fatal("not a replay")
	}
	if _, e = processor.OnMessage(second); e != nil {
		t.Fatal("completed replay requires deleted body", e)
	}
	if e = input.EndTransaction(second, true); e != nil {
		t.Fatal(e)
	}
	if e = processor.OnCommit(second); e != nil {
		t.Fatal(e)
	}
	if discoveries != 1 {
		t.Fatal("replayed discovery", discoveries)
	}
	raw, e := os.ReadFile(filepath.Join(root, "results.jsonl"))
	if e != nil || strings.Count(string(raw), "\n") != 1 {
		t.Fatal("sink replay", string(raw), e)
	}
	for pass := 0; pass < 100; pass++ {
		debt, err := native.ProjectReports(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if debt == 0 {
			break
		}
		if pass == 99 {
			t.Fatal("report debt did not drain")
		}
	}
	records, e := ledger.Records(ctx, report.RecordQuery{Limit: 50})
	if e != nil || len(records) != 1 {
		t.Fatal("native report replay", len(records), e)
	}
	// An unproven response remains a visible failure, never a silent drop.
	var response message.FetcherResponse
	response.URI = "http://fixture.test/new"
	response.RequestID = types.NewV4()
	response.StoreKey = key
	unknown, _ := types.NewMessage(response, types.FetcherResponseType)
	if _, e = processor.OnMessage(unknown); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("unproven missing body suppressed", e)
	}
	// A changed sink contract must not reuse another contract's completion.
	processor.CompletionScope = strings.Repeat("b", 64)
	if _, e = processor.OnMessage(m); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("changed contract skipped", e)
	}
}

type completionTestStore struct {
	complete bool
	read     func(int) (bool, error)
	reads    int
	writeErr error
	writes   int
}

func (s *completionTestStore) AnalysisCompleted(context.Context, message.AnalysisCompletion) (bool, error) {
	s.reads++
	if s.read != nil {
		return s.read(s.reads)
	}
	return s.complete, nil
}
func (s *completionTestStore) CompleteAnalysis(context.Context, message.AnalysisCompletion) error {
	s.writes++
	if s.writeErr != nil {
		return s.writeErr
	}
	s.complete = true
	return nil
}
func TestAnalysisCompletionRequiresAllStagesAndHandlesConcurrentMissingBody(t *testing.T) {
	for _, mode := range []string{"success", "discovery", "sink", "extraction", "receipt", "lookup", "concurrent", "partial concurrent", "partial unknown", "unknown", "custom"} {
		t.Run(mode, func(t *testing.T) {
			failure := errors.New("controlled durability failure")
			s := &completionTestStore{}
			m, _ := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/", RequestID: "request"}, StoreKey: "body"}, types.FetcherResponseType)
			extraction := analysisTestWorker{call: func(types.Message) (interface{}, error) {
				if mode == "partial concurrent" || mode == "partial unknown" {
					return message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}}}, errors.New("URL extraction: no such file or directory")
				}
				if mode == "concurrent" || mode == "unknown" {
					return nil, os.ErrNotExist
				}
				if mode == "extraction" {
					return nil, failure
				}
				return message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}}}, nil
			}}
			saved := 0
			w := &AnalysisSink{Extraction: extraction, Discovery: analysisTestWorker{call: func(types.Message) (interface{}, error) {
				if mode == "discovery" {
					return nil, failure
				}
				return nil, nil
			}}, Sink: analysisTestWorker{call: func(types.Message) (interface{}, error) {
				saved++
				if mode == "sink" {
					return nil, failure
				}
				return nil, nil
			}}, Completions: s, CompletionScope: strings.Repeat("a", 64)}
			if mode == "receipt" {
				s.writeErr = failure
			}
			if mode == "lookup" {
				s.read = func(int) (bool, error) { return false, failure }
			}
			if mode == "concurrent" || mode == "partial concurrent" {
				s.read = func(n int) (bool, error) { return n == 2, nil }
			}
			if mode == "custom" {
				w.Completions = nil
			}
			_, e := w.OnMessageContext(context.Background(), m)
			if mode == "success" {
				if e != nil || !s.complete || saved != 1 {
					t.Fatal(e, s, saved)
				}
			} else if mode == "concurrent" || mode == "partial concurrent" {
				if e != nil || s.writes != 0 || saved != 0 {
					t.Fatal(e, s, saved)
				}
			} else if mode == "custom" {
				if e != nil || s.writes != 0 || saved != 1 {
					t.Fatal(e, s, saved)
				}
			} else {
				if e == nil || s.complete {
					t.Fatal("failure created proof", mode, e, s)
				}
			}
		})
	}
}

// The baseline differs only by the optional completion capability. Both paths
// perform identical extraction, native discovery and synchronous JSONL writes.
func BenchmarkAnalysisCompletionPipeline(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		name := "Baseline"
		if enabled {
			name = "Receipts"
		}
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			root := b.TempDir()
			p, e := protection.Open(filepath.Join(root, "policy.sqlite"))
			if e != nil {
				b.Fatal(e)
			}
			defer p.Close()
			nativeRoot := filepath.Join(root, "native")
			if e = os.MkdirAll(nativeRoot, 0700); e != nil {
				b.Fatal(e)
			}
			layout, e := next.NewLayout(nativeRoot, 4)
			if e != nil {
				b.Fatal(e)
			}
			for i := range layout.Shards {
				layout.Shards[i].ID = fmt.Sprintf("benchmark-shard-%d", i)
				layout.Shards[i].Token = fmt.Sprintf("benchmark-owner-%d", i)
				layout.Shards[i].Path = filepath.Join(nativeRoot, fmt.Sprintf("shard-%d.sqlite", i))
			}
			if e = next.WriteLayout(filepath.Join(nativeRoot, "ownership.json"), layout); e != nil {
				b.Fatal(e)
			}
			native, e := next.OpenSpineQueue(ctx, nativeRoot, next.ReadyQueueOptions{Key: "completion-benchmark", Strategy: next.BreadthFirst, MaxPending: 4096, HistoryBytes: 1 << 20, Policy: p}, 4)
			if e != nil {
				b.Fatal(e)
			}
			defer native.Close()
			ledger, e := report.Open(filepath.Join(root, "report.sqlite"), false)
			if e != nil {
				b.Fatal(e)
			}
			defer ledger.Close()
			if e = native.BindReportProjection(ledger); e != nil {
				b.Fatal(e)
			}
			drain := func() {
				for pass := 0; pass < 1000; pass++ {
					debt, err := native.ProjectReports(ctx)
					if err != nil {
						b.Fatal(err)
					}
					if debt == 0 {
						return
					}
				}
				b.Fatal("report debt did not drain")
			}
			store := objectstore.NewFilesystemObjectStore(objectstore.FilesystemObjectStoreParams{Path: filepath.Join(root, "objects")})
			sink, e := worker.NewJSONLWorker(worker.JSONLParams{Path: filepath.Join(root, "results.jsonl")})
			if e != nil {
				b.Fatal(e)
			}
			w := &AnalysisSink{Extraction: extractor.NewCompositeExtractorWorker(extractor.CompositeArgs{ObjectStore: store, Enabled: []string{"title", "url"}}), Discovery: &Discovery{Service: native, Scope: "open_web"}, Sink: sink, Policy: p, CompletionScope: strings.Repeat("a", 64)}
			if enabled {
				w.Completions = native
			}
			defer w.OnComplete()
			body := "<html><title>Harmless benchmark</title><p>" + strings.Repeat("ordinary synthetic text ", 350) + "</p></html>"
			inputs := make([]types.Message, b.N)
			for n := range inputs {
				key := types.UUID(fmt.Sprintf("00000000-0000-4000-8000-%012x", n))
				if _, e = store.Put(key, strings.NewReader(body)); e != nil {
					b.Fatal(e)
				}
				inputs[n], _ = types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: fmt.Sprintf("http://fixture-%d.test/page-%d", n%32, n), RequestID: types.UUID(fmt.Sprintf("10000000-0000-4000-8000-%012x", n))}, StoreKey: key, Success: true, HTTPCode: 200, Timestamp: int64(n + 1)}, types.FetcherResponseType)
				inputs[n].ID = fmt.Sprintf("20000000-0000-4000-8000-%012x", n)
			}
			syncs := native.Performance()["native_sync_commits"]
			b.ReportAllocs()
			b.ResetTimer()
			for n, m := range inputs {
				if _, e = w.OnMessageContext(ctx, m); e != nil {
					b.Fatal(e)
				}
				if n%32 == 31 {
					drain()
				}
				if e = w.OnCommit(m); e != nil {
					b.Fatal(e)
				}
			}
			drain()
			b.StopTimer()
			b.ReportMetric(float64(native.Performance()["native_sync_commits"]-syncs)/float64(b.N), "syncs/op")
		})
	}
}

func TestAnalysisCompletionScopePreservesContractsAndExpertIntegers(t *testing.T) {
	first, e := analysisCompletionScope(json.RawMessage(`{"enabled":["title"],"opaque":9007199254740993123}`), config.Config{})
	if e != nil {
		t.Fatal(e)
	}
	reordered, e := analysisCompletionScope(json.RawMessage(`{ "opaque":9007199254740993123, "enabled": ["title"] }`), config.Config{})
	if e != nil || first != reordered {
		t.Fatal("formatting invalidated completed work", e)
	}
	changed, e := analysisCompletionScope(json.RawMessage(`{"enabled":["title"],"opaque":9007199254740993124}`), config.Config{})
	if e != nil || changed == first {
		t.Fatal("integer precision lost", e)
	}
	changed, e = analysisCompletionScope(json.RawMessage(`{"enabled":["title","url"],"opaque":9007199254740993123}`), config.Config{})
	if e != nil || changed == first {
		t.Fatal("changed analysis reused scope", e)
	}
}

func TestAnalysisCompletionScopeIncludesRuntimeContentContract(t *testing.T) {
	raw := json.RawMessage(`{"enabled":["custom"]}`)
	conf := config.Config{ContentBodyFields: []string{"first", "second"}, RuntimeCrawlID: "crawl", RuntimeRunID: "run"}
	first, e := analysisCompletionScope(raw, conf)
	if e != nil {
		t.Fatal(e)
	}
	conf.ContentBodyFields = []string{"second", "first"}
	same, e := analysisCompletionScope(raw, conf)
	if e != nil || same != first {
		t.Fatal("body declaration order changed scope", e)
	}
	conf.ContentBodyFields = []string{"third"}
	changed, e := analysisCompletionScope(raw, conf)
	if e != nil || changed == first {
		t.Fatal("new body output reused scope", e)
	}
	conf.ContentBodyFields = []string{"first", "second"}
	conf.RuntimeRunID = "next-run"
	changed, e = analysisCompletionScope(raw, conf)
	if e != nil || changed == first {
		t.Fatal("another run reused scope", e)
	}
}

func TestExpandedDetectionPreservesLegacyCompletionScopes(t *testing.T) {
	settings := trap.Default()
	// Recorded from checkpoint 28df68f, before the new evidence contract.
	for _, fixture := range []struct {
		configuration config.Config
		want          string
	}{
		{config.Config{}, "3b7c558d22e235b1112c9e8342c7be1a71520b46db3d42788d570330c3303627"},
		{config.Config{Traps: &settings}, "27fcc9bbcd7e66a1ad0aab13626348cc12103add6fffe28a44632303fb3ff50a"},
	} {
		got, e := analysisCompletionScope(json.RawMessage(`{"enabled":["title"],"opaque":9007199254740993123}`), fixture.configuration)
		if e != nil || got != fixture.want {
			t.Fatal("legacy completion proof invalidated", got, fixture.want, e)
		}
	}
	settings.Expanded = trap.ExpandedDefault()
	got, e := analysisCompletionScope(json.RawMessage(`{"enabled":["title"],"opaque":9007199254740993123}`), config.Config{Traps: &settings})
	if e != nil || got == "27fcc9bbcd7e66a1ad0aab13626348cc12103add6fffe28a44632303fb3ff50a" {
		t.Fatal("new evidence contract reused legacy completion proof", got, e)
	}
}
