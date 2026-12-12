package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

func TestProtectionCleansReportHeadsBeforeScanningPendingFrames(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "spine"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 8, HistoryBytes: 1 << 20, Policy: policy, NativeURLAccounting: true}, 4)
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
	blocked := "http://blocked.test/"
	allowed := "http://allowed.test/"
	for i, uri := range []string{blocked, allowed} {
		owner := q.ownerIndex(site.Key(uri))
		if _, err := sources[owner].Store.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: fmt.Sprint("stored-", i), Visited: []string{uri}, Record: &report.SavedRecord{URI: uri, Key: fmt.Sprint("record-", i), Timestamp: int64(i + 1), Outcome: "success", Status: 200}}); err != nil {
			t.Fatal(err)
		}
	}
	// This pending frame must be rewritten, but it need not block projection
	// from unrelated shards. Block its commit to model a long frame backlog.
	frameOwner := (q.ownerIndex(site.Key(blocked)) + 1) % len(sources)
	var pending Work
	for i := 0; i < 10000; i++ {
		uri := fmt.Sprintf("http://pending-%d.test/", i)
		if q.ownerIndex(site.Key(uri)) == frameOwner {
			pending = Work{URL: uri, Origin: "http://" + site.Key(uri), Site: site.Key(uri), Source: blocked}
			break
		}
	}
	if pending.URL == "" {
		t.Fatal("pending shard fixture unavailable")
	}
	if _, err := sources[frameOwner].Store.Append(ctx, "pending", []Work{pending}); err != nil {
		t.Fatal(err)
	}
	if _, err := policy.Trigger(blocked, "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if debt, err := q.ProjectReports(ctx); err != nil || debt == 0 {
		t.Fatal("blocked report prefix did not enter bounded recovery", debt, err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	store := sources[frameOwner].Store
	store.commitBatch = func(batch *pebble.Batch) error {
		reader := batch.Reader()
		for {
			_, key, _, ok, err := reader.Next()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if len(key) == 9 && key[0] == 'p' {
				close(entered)
				<-release
				break
			}
		}
		return batch.Commit(pebble.Sync)
	}
	done := make(chan error, 1)
	go func() {
		done <- q.PurgeMatching(ctx, func(uri string) bool { return strings.Contains(uri, "blocked.test") })
	}()
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("pending frame cleanup did not reach its barrier")
	}
	for i := 0; i < 4; i++ {
		if _, err := q.ProjectReports(ctx); err != nil {
			t.Fatal("unrelated reports waited for pending-frame cleanup", err)
		}
	}
	records, err := receiver.Records(ctx, report.RecordQuery{Limit: 50})
	if err != nil || len(records) != 1 || records[0].URI != allowed {
		t.Fatal("unrelated report did not progress", len(records), err)
	}
}
