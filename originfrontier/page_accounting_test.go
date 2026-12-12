package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeAccountingFixtureImportsProjectsAndRestarts(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			policy, root := pageQueueFixture(t)
			receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			var legacy []report.URL
			for i := 0; i < 260; i++ {
				legacy = append(legacy, report.URL{URI: fmt.Sprintf("http://host-%d.test/page", i)})
			}
			if err = receiver.Discover(ctx, legacy); err != nil {
				t.Fatal(err)
			}
			if err = receiver.Response(ctx, legacy[0].URI, 200); err != nil {
				t.Fatal(err)
			}
			options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 8 << 20, Policy: policy}
			open := func() *PagedQueue {
				cores := make([]*Core, shards)
				for i := range cores {
					cores[i] = NewCore()
				}
				q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, cores)
				if err != nil {
					t.Fatal(err)
				}
				return q
			}
			q := open()
			defer func() { q.Close() }()
			if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
				t.Fatal(err)
			}
			analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: legacy[1].URI}, HTTPCode: 200, Success: true, Timestamp: 1}}
			edges := []report.URL{{URI: "http://new.test/", Origin: analysis.URI}, {URI: legacy[0].URI, Origin: analysis.URI}}
			for i := 0; i < 2; i++ {
				if handled, err := q.CommitAnalysis(ctx, "same-delivery", analysis, nil, edges); err != nil || !handled {
					t.Fatal(handled, err)
				}
			}
			drainNativeProjection(t, ctx, q)
			counts, err := receiver.Counts(ctx)
			if err != nil || counts.Known != 261 || counts.Visited != 2 || counts.Edges != 2 {
				t.Fatal(counts, err)
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			q = open()
			if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
				t.Fatal(err)
			}
			if handled, err := q.CommitAnalysis(ctx, "same-delivery", analysis, nil, edges); err != nil || !handled {
				t.Fatal(handled, err)
			}
			drainNativeProjection(t, ctx, q)
			after, err := receiver.Counts(ctx)
			if err != nil || after.Known != counts.Known || after.Visited != counts.Visited || after.Edges != counts.Edges {
				t.Fatal(after, counts, err)
			}
			if err = receiver.RecordDiscovery(ctx, "legacy-bypass", analysis, []report.URL{{URI: "http://bypass.test/"}}); err == nil {
				t.Fatal("legacy writer accepted after cutover")
			}
		})
	}
}

func TestNativeParallelImportJoinsFailedOwnersAndResumes(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var urls []report.URL
	for i := 0; i < 260; i++ {
		urls = append(urls, report.URL{URI: fmt.Sprintf("http://host-%d.test/", i)})
	}
	if err = receiver.Discover(ctx, urls); err != nil {
		t.Fatal(err)
	}
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 8 << 20, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore(), NewCore(), NewCore(), NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	sources[0].Store.commitBatch = func(b *pebble.Batch) error { close(entered); <-release; return b.Commit(pebble.Sync) }
	boom := errors.New("injected independent owner failure")
	sources[1].Store.commitBatch = func(*pebble.Batch) error { return boom }
	finished := make(chan error, 1)
	go func() { finished <- q.BindReportProjectionContext(ctx, receiver) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("parallel owner never received import")
	}
	select {
	case err := <-finished:
		t.Fatal("import returned while another owner was still writing", err)
	default:
	}
	close(release)
	if err = <-finished; !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if active, err := receiver.NativeURLAccountingActive(ctx); err != nil || active {
		t.Fatal("partial import activated receiver", active, err)
	}
	q.Close()
	q = open()
	defer q.Close()
	if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
		t.Fatal("partial owner receipts did not resume", err)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 260 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
}

func TestNativeAccountingFixtureRecoversReceiverActivationBeforeOwnerCommit(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err = receiver.Discover(ctx, []report.URL{{URI: "http://legacy.test/"}}); err != nil {
		t.Fatal(err)
	}
	options := ReadyQueueOptions{Key: root, NativeURLAccounting: true, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 4 << 20, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("injected crash after receiver activation")
	sources[0].Store.commitBatch = func(b *pebble.Batch) error {
		active, err := receiver.NativeURLAccountingActive(ctx)
		if err != nil {
			return err
		}
		if active {
			return boom
		}
		return b.Commit(pebble.Sync)
	}
	if err = q.BindReportProjectionContext(ctx, receiver); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if q.nativeURLAccounting.Load() {
		t.Fatal("failed startup enabled writers")
	}
	q.Close()
	q = open()
	defer q.Close()
	if err = q.BindReportProjectionContext(ctx, receiver); err != nil {
		t.Fatal(err)
	}
	if !q.nativeURLAccounting.Load() {
		t.Fatal("verified activation did not resume")
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal(counts, err)
	}
}

func TestNativeAccountingCutoverKeepsLegacyDeliveryIdentity(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	options := ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 4 << 20, Policy: policy}
	open := func() *PagedQueue {
		q, err := OpenSpineCaptureQueue(ctx, root+"/spine", options, []*Core{NewCore()})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://source.test/"}, HTTPCode: 200, Success: true, Timestamp: 1}}
	requests := []message.FetcherRequest{{URI: "http://target.test/", Origin: analysis.URI}}
	edges := []report.URL{{URI: requests[0].URI, Origin: analysis.URI}}
	if _, err = q.CommitAnalysis(ctx, "unfinished-legacy-delivery", analysis, requests, edges); err != nil {
		t.Fatal(err)
	}
	// Leave the receiver unprojected: startup must settle it before importing.
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	options.NativeURLAccounting = true
	q = open()
	defer q.Close()
	if err = q.BindReportProjection(receiver); err != nil {
		t.Fatal(err)
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		t.Fatal(err)
	}
	before := sources[0].Store.view.Load().Next
	if _, err = q.CommitAnalysis(ctx, "unfinished-legacy-delivery", analysis, requests, edges); err != nil {
		t.Fatal(err)
	}
	if next := sources[0].Store.view.Load().Next; next != before {
		t.Fatal("migration replay created new effects", before, next)
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 2 || counts.Visited != 1 || counts.Edges != 1 {
		t.Fatal(counts, err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	options.NativeURLAccounting = false
	q = open()
	if err = q.BindReportProjection(receiver); err == nil {
		t.Fatal("legacy fixture reopened native authority")
	}
}
