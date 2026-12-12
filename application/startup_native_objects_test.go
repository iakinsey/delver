package application

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	next "github.com/iakinsey/delver/originfrontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/resource/objectstore"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestStartupObjectsRetainsNativeOutboxBeforeDownstreamTransfer(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unfinished", true: "failed"}[failed], func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			policy, err := protection.Open(filepath.Join(root, "policy.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer policy.Close()
			options := next.ReadyQueueOptions{Key: root, Strategy: next.HostDiverse, MaxPending: 16, MaxAttempts: 1, HistoryBytes: 1 << 20, ResidentHeads: true, Policy: policy}
			q, err := next.OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if q != nil {
					q.Close()
				}
			}()
			if _, err = q.Discover(ctx, []message.FetcherRequest{{URI: "http://fixture.test/"}}, false); err != nil {
				t.Fatal(err)
			}
			if err = q.Start(); err != nil {
				t.Fatal(err)
			}
			var delivery types.Message
			select {
			case delivery = <-q.GetChannel():
			case <-time.After(3 * time.Second):
				t.Fatal("no delivery")
			}
			var request message.FetcherRequest
			if err = json.Unmarshal(delivery.Message, &request); err != nil {
				t.Fatal(err)
			}
			objects := objectstore.NewFilesystemObjectStore(objectstore.FilesystemObjectStoreParams{Path: filepath.Join(root, "objects")})
			retained, orphan := types.NewV4(), types.NewV4()
			for _, key := range []types.UUID{retained, orphan} {
				if _, err = objects.Put(key, bytes.NewBufferString("harmless response fixture")); err != nil {
					t.Fatal(err)
				}
			}
			response, err := types.NewMessage(message.FetcherResponse{FetcherRequest: request, StoreKey: retained, Success: true, HTTPCode: 200}, types.FetcherResponseType)
			if err != nil {
				t.Fatal(err)
			}
			if err = q.SaveOutputs(delivery, []types.Message{response}); err != nil {
				t.Fatal(err)
			}
			if failed {
				if err = q.EndTransaction(delivery, false); err != nil {
					t.Fatal(err)
				}
			}
			if err = q.Close(); err != nil {
				t.Fatal(err)
			}
			q, err = next.OpenSpineQueue(ctx, filepath.Join(root, "native"), options, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err = reconcileStartupObjects(map[string]interface{}{"objects": objects, "requests": q}); err != nil {
				t.Fatal(err)
			}
			file, err := objects.Get(retained)
			if err != nil {
				t.Fatalf("startup deleted a durable native outbox response: %v", err)
			}
			file.Close()
			if _, err = objects.Get(orphan); !os.IsNotExist(err) {
				t.Fatal("unreferenced object was retained", err)
			}
		})
	}
}
