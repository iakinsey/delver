package crawler

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/types/message"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/worker"
)

func TestProjectionRunsThroughExistingWorkerContract(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	q, e := next.OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), next.ReadyQueueOptions{Key: "fixture", Strategy: next.BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, ResidentHeads: true}, []*next.Core{next.NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		t.Fatal(e)
	}
	if _, e = sources[0].Store.CommitEffects(ctx, next.NativeEffects{Identity: "analysis", Visited: []string{"http://site.test/"}}); e != nil {
		t.Fatal(e)
	}
	controller, e := flow.New(ctx, root, flow.Default(), nil)
	if e != nil {
		t.Fatal(e)
	}
	defer controller.Close()
	var w worker.Worker = &Projection{Queue: q, controller: controller}
	if _, e = w.(worker.ContextWorker).OnMessageContext(ctx, types.Message{}); e != nil {
		t.Fatal(e)
	}
	counts, e := receiver.Counts(ctx)
	if e != nil || counts.Visited != 1 {
		t.Fatal(counts, e)
	}
	if _, e = w.OnMessage(types.Message{}); e != nil {
		t.Fatal(e)
	}
	if w.(*Projection).Wakeup() != q.ReportWakeup() {
		t.Fatal("maintenance wakeup did not use the existing job protocol")
	}
	if got := controller.Snapshot().Latencies["frontier_maintenance_pass"].Count; got != 2 {
		t.Fatal("worker deliveries missing from complete maintenance timing", got)
	}
	bulk := &Projection{Queue: q, BulkPoll: true, bulkWake: make(chan struct{}, 1)}
	inputs := make([]next.NativeEffects, 130)
	for i := range inputs {
		inputs[i] = next.NativeEffects{Identity: fmt.Sprint("bulk-", i), Record: &report.SavedRecord{URI: "http://site.test/", Key: fmt.Sprint("record-", i), Outcome: "failed", Timestamp: int64(i + 1)}}
	}
	for start := 0; start < len(inputs); start += 128 {
		if _, err := sources[0].Store.CommitEffectsBatch(ctx, inputs[start:min(start+128, len(inputs))]); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-bulk.Wakeup():
		t.Fatal("foreground write bypassed bulk polling cadence")
	default:
	}
	if _, err := bulk.OnMessageContext(ctx, types.Message{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bulk.Wakeup(): // bounded source-event limit reached; continue now
	default:
		t.Fatal("full prefix was left waiting for the next poll")
	}
	if _, err := bulk.OnMessageContext(ctx, types.Message{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-bulk.Wakeup():
		t.Fatal("partial prefix caused an immediate polling loop")
	default:
	}
	records, err := receiver.Records(ctx, report.RecordQuery{Limit: 200})
	if err != nil || len(records) != len(inputs) {
		t.Fatal("bulk projection lost attempts", len(records), err)
	}
}

func TestNativeProjectionUsesExistingJobWakeupWithoutPollingDelay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, e := protection.Open(filepath.Join(root, "policy.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer policy.Close()
	q, e := next.OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), next.ReadyQueueOptions{Key: "fixture", Strategy: next.BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy}, []*next.Core{next.NewCore()})
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	receiver, e := report.Open(filepath.Join(root, "report.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	if e = q.BindReportProjection(receiver); e != nil {
		t.Fatal(e)
	}
	manager := worker.NewJobManager(&Projection{Queue: q}, nil, time.Hour)
	go manager.Start()
	defer manager.Stop()
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
	if handled, e := q.CommitAnalysis(ctx, "delivery", analysis, nil, nil); e != nil || !handled {
		t.Fatal(handled, e)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		counts, e := receiver.Counts(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if counts.Visited == 1 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("ordinary job manager waited for polling instead of native report wakeup")
}

// One wake must drain multiple bounded prefixes even when no further input
// arrives. Otherwise a prompt first pass can conceal a stranded report tail.
func TestNativeProjectionWakeDrainsBurstAcrossPasses(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	q, err := next.OpenSpineCaptureQueue(ctx, filepath.Join(root, "queue"), next.ReadyQueueOptions{Key: "burst", Strategy: next.BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy}, []*next.Core{next.NewCore()})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	// Store-level input deliberately provides no resource-level wakeup.
	for start := 0; start < 260; start += 128 {
		inputs := make([]next.NativeEffects, 0, 128)
		for i := start; i < min(start+128, 260); i++ {
			key := fmt.Sprintf("burst-%d", i)
			inputs = append(inputs, next.NativeEffects{Identity: key, Record: &report.SavedRecord{Key: key, Host: "source.test", URI: "http://source.test/", Outcome: "failed", Timestamp: int64(i + 1)}})
		}
		if _, err = sources[0].Store.CommitEffectsBatch(ctx, inputs); err != nil {
			t.Fatal(err)
		}
	}
	manager := worker.NewJobManager(&Projection{Queue: q}, nil, time.Hour)
	go manager.Start()
	defer manager.Stop()
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1000}}
	if handled, err := q.CommitAnalysis(ctx, "last-delivery", analysis, nil, nil); err != nil || !handled {
		t.Fatal(handled, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		complete := true
		for _, window := range []struct {
			from, to int64
			count    int
		}{{1, 128, 128}, {129, 260, 132}, {1000, 1000, 1}} {
			records, err := receiver.Records(ctx, report.RecordQuery{Limit: 200, From: window.from, To: window.to})
			if err != nil {
				t.Fatal(err)
			}
			complete = complete && len(records) == window.count
		}
		if complete {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("report tail waited for another input or periodic poll")
}

func TestLifecycleContinuationSurvivesOtherWorkerTurnsWithoutTimerDelay(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprint(bulk), func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer policy.Close()
			options := next.ReadyQueueOptions{Key: root, Strategy: next.BreadthFirst, MaxPending: 1024, HistoryBytes: 1 << 20, NativeURLAccounting: true, NativeSourceRouting: true, Policy: policy}
			path := filepath.Join(root, "queue")
			q, err := next.OpenSpineQueue(ctx, path, options, 1)
			if err != nil {
				t.Fatal(err)
			}
			sources, err := q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			for page := 0; page < 3; page++ {
				var work []next.Work
				for slot := 0; slot < 128; slot++ {
					work = append(work, next.Work{URL: fmt.Sprintf("http://fixture.test/%d/%d", page, slot), Origin: "http://fixture.test", Site: "fixture.test"})
				}
				if _, err = sources[0].Store.Append(ctx, fmt.Sprint(page), work); err != nil {
					t.Fatal(err)
				}
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			settings := next.LifecyclePolicy{CompletedFor: time.Hour, FailedFor: time.Hour, DedupFor: 2 * time.Hour}
			options.Lifecycle = &settings
			q, err = next.OpenSpineQueue(ctx, path, options, 1)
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
			p := &Projection{Queue: q, BulkPoll: bulk, bulkWake: make(chan struct{}, 1)}
			p.turn.Store(5)
			if _, err = p.OnMessageContext(ctx, types.Message{}); err != nil {
				t.Fatal(err)
			}
			if !q.LifecycleMaintenancePending() {
				t.Fatal("bounded backfill lost its continuation")
			}
			turns := 0
			for q.LifecycleMaintenancePending() {
				turns++
				if turns > 200 {
					t.Fatal("maintenance did not drain bounded work")
				}
				select {
				case <-p.Wakeup():
				default:
					t.Fatal("continuation stalled behind an empty report turn", turns)
				}
				if _, err = p.OnMessageContext(ctx, types.Message{}); err != nil {
					t.Fatal(err)
				}
			}
			sources, err = q.NativeReportSources()
			if err != nil {
				t.Fatal(err)
			}
			scanned, done, err := sources[0].Store.ReconcileLifecycleActivity(ctx, 128)
			if err != nil || !done || scanned != 0 {
				t.Fatal("worker stopped before durable backfill completed", scanned, done, err)
			}
		})
	}
}
