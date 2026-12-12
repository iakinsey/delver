package integration

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// This uses the real existing worker queue. It proves that the frontier need
// not duplicate leases, execution generations, or completion receipts merely to
// recover a crash between queue acceptance and forgetting pending frontier work.
func TestQueueOwnsDeliveryAcrossFrontierReplay(t *testing.T) {
	ctx := context.Background()
	q, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(t.TempDir(), "queue"), CrawlID: "new-frontier-test", MaxAttempts: 3, AcceptFrontierGenerations: true})
	if err != nil {
		t.Fatal(err)
	}
	defer q.(interface{ Close() error }).Close()
	if err = q.Start(); err != nil {
		t.Fatal(err)
	}
	a := next.NewActor(8)
	defer a.Stop(ctx)
	w := next.Work{ID: 7, URL: "https://fixture.test/page", Origin: "https://fixture.test", Site: "fixture.test", Depth: 2}
	if _, err = a.Offer(ctx, []next.Work{w}); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(message.FetcherRequest{URI: w.URL, Depth: w.Depth, RequestID: "queue-owned-id"})
	if err != nil {
		t.Fatal(err)
	}
	outgoing := types.Message{ID: "queue-owned-id", MessageType: types.FetcherRequestType, Message: body}
	if err = q.Put(outgoing, 0); err != nil {
		t.Fatal(err)
	}
	var delivery types.Message
	select {
	case delivery = <-q.GetChannel():
	case <-time.After(time.Second):
		t.Fatal("queue did not deliver accepted work")
	}
	// Lost frontier consume/checkpoint: the pending URL appears again while the
	// queue still owns a lease. Replaying the enqueue cannot claim another lease.
	if err = q.Put(outgoing, 0); err != nil {
		t.Fatal(err)
	}
	if err = q.EndTransaction(delivery, true); err != nil {
		t.Fatal(err)
	}
	// It may also reappear after completion; no frontier receipt is required.
	if err = q.Put(outgoing, 0); err != nil {
		t.Fatal(err)
	}
	if consumed, err := a.Consume(ctx, []uint64{w.ID}); err != nil || len(consumed) != 1 {
		t.Fatal(consumed, err)
	}
	select {
	case duplicate := <-q.GetChannel():
		t.Fatal("duplicate execution from frontier replay", duplicate.ID)
	case <-time.After(75 * time.Millisecond):
	}
	if added, err := a.Discover(ctx, []next.Work{{URL: w.URL, Origin: w.Origin, Site: w.Site, Depth: w.Depth}}); err != nil || added != 0 {
		t.Fatal(added, err)
	}
}
