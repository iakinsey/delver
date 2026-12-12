package originfrontier

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/types/message"
)

func TestStoppedNativeCountsRetainPendingWorkWithoutClosedOwnerError(t *testing.T) {
	q, ledger, _ := receiptExportFixture(t, 1)
	ctx := context.Background()
	for _, uri := range []string{"http://stop-one.test/", "http://stop-two.test/"} {
		if _, err := q.Discover(ctx, []message.FetcherRequest{{URI: uri}}, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case input := <-q.GetChannel():
		if err := q.EndTransaction(input, true); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending native delivery unavailable")
	}
	if err := q.Stop(); err != nil {
		t.Fatal(err)
	}
	counts, err := q.Counts()
	if err != nil || counts["pending_and_active"] != 1 || counts["pending"] != 1 || counts["completed"] != 1 || counts["leased"] != 0 || q.Len() != 1 {
		t.Fatal("final counts lost pending work or retained closed dispatch ownership", counts, err)
	}
	counts["pending"] = -100
	again, err := q.Counts()
	if err != nil || again["pending"] != 1 {
		t.Fatal("caller changed final snapshot", again, err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(q.options.Layout.Shards[0].Path)
	reopened, err := OpenSpineQueue(ctx, root, q.options, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err = reopened.BindReportProjection(ledger); err != nil {
		t.Fatal(err)
	}
	after, err := reopened.Counts()
	if err != nil || after["pending_and_active"] != 1 || after["completed"] != 1 {
		t.Fatal("final reporting changed durable crawl state", after, err)
	}
}
