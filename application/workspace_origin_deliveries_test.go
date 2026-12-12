package application

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/queue"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestOriginMigrationReconcilesDurableResponsesWithoutConsumingQueues(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	params := frontier.StoreParams{Path: filepath.Join(root, "frontier")}
	legacy, err := frontier.OpenStore(params)
	if err != nil {
		t.Fatal(err)
	}
	requests := []message.FetcherRequest{}
	for _, uri := range []string{"https://file.test/", "https://outbox.test/", "https://stale.test/"} {
		if err = legacy.Admit(ctx, message.FetcherRequest{URI: uri}); err != nil {
			t.Fatal(err)
		}
		page, err := legacy.ReadPrimaryMigrationPage(ctx, "", 128)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Records {
			if row.Candidate.Request.URI != uri {
				continue
			}
			c, err := legacy.Reserve(ctx, row.Candidate)
			if err != nil {
				t.Fatal(err)
			}
			if err = legacy.Published(c); err != nil {
				t.Fatal(err)
			}
			requests = append(requests, c.Request)
		}
	}
	if err = legacy.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := frontier.OpenMigrationSource(params)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	envelope := func(r message.FetcherRequest) types.Message {
		raw, err := json.Marshal(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: r, HTTPCode: 200, Success: true}})
		if err != nil {
			t.Fatal(err)
		}
		return types.Message{ID: string(r.RequestID), Message: raw}
	}
	fileParams := queue.FileQueueParams{Name: "analyzed", Path: filepath.Join(root, "analyzed"), DlqPath: filepath.Join(root, "analyzed-failed"), MaxAttempts: 3}
	q := queue.NewFileQueue(fileParams)
	if err = q.Put(envelope(requests[0]), 0); err != nil {
		t.Fatal(err)
	}
	stale := requests[2]
	stale.FrontierGeneration = "old-generation"
	if err = q.Put(envelope(stale), 0); err != nil {
		t.Fatal(err)
	}
	if err = q.Stop(); err != nil {
		t.Fatal(err)
	}
	requestParams := queue.CrawlQueueParams{Path: filepath.Join(root, "requests"), CrawlID: "run", MaxAttempts: 3}
	requestQueue, err := queue.NewCrawlQueue(requestParams)
	if err != nil {
		t.Fatal(err)
	}
	rawRequest, _ := json.Marshal(requests[1])
	m := types.Message{ID: "pending-fetch", MessageType: types.FetcherRequestType, Message: rawRequest}
	if err = requestQueue.Put(m, 0); err != nil {
		t.Fatal(err)
	}
	if err = requestQueue.(queue.OutputStore).SaveOutputs(m, []types.Message{envelope(requests[1])}); err != nil {
		t.Fatal(err)
	}
	if err = requestQueue.(interface{ Close() error }).Close(); err != nil {
		t.Fatal(err)
	}
	fileRaw, _ := json.Marshal(fileParams)
	requestRaw, _ := json.Marshal(requestParams)
	app := config.Application{Resources: []config.Resource{{Name: "analyzed", Type: "file_queue", Parameters: fileRaw}, {Name: "legacy_requests", Type: "crawl_queue", Parameters: requestRaw}}}
	for n := 0; n < 2; n++ {
		if err = reconcileOriginDeliveries(ctx, root, app, source); err != nil {
			t.Fatal(err)
		}
	}
	page, err := source.ReadPrimaryMigrationPage(ctx, "", 128)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Records {
		wantDone := row.Candidate.Request.URI != stale.URI
		if (row.Candidate.Terminal != 0) != wantDone {
			t.Fatalf("incorrect recovery outcome: %s %s", row.Candidate.Request.URI, row.Candidate.State)
		}
	}
	if q.Len() != 2 {
		t.Fatal("analysis deliveries consumed", q.Len())
	}
	requestQueue, err = queue.NewCrawlQueue(requestParams)
	if err != nil {
		t.Fatal(err)
	}
	defer requestQueue.(interface{ Close() error }).Close()
	outputs, found, err := requestQueue.(queue.OutputStore).LoadOutputs(m)
	if err != nil || !found || len(outputs) != 1 {
		t.Fatal("outbox ownership lost", found, len(outputs), err)
	}
}

func TestOriginResponseInventoryRejectsActiveQueueAndCancellation(t *testing.T) {
	dir := t.TempDir()
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	visit := func(types.Message) error { t.Fatal("visited active queue"); return nil }
	if err = visitOriginResponseFiles(context.Background(), dir, visit); err == nil {
		t.Fatal("active queue lock ignored")
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err = visitOriginResponseFiles(ctx, dir, visit); err == nil {
		t.Fatal("cancelled inventory succeeded")
	}
}
