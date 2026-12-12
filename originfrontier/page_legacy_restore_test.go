package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/queue"
)

func TestLegacyWorkProjectionPreservesShardDeliveriesAndFreshBacklog(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, _ := workExportFixture(t, shards)
			root := t.TempDir()
			params := frontier.StoreParams{Path: filepath.Join(root, "legacy"), MaxPending: 1}
			old, err := frontier.OpenStore(params)
			if err != nil {
				t.Fatal(err)
			}
			if err = old.Close(); err != nil {
				t.Fatal(err)
			}
			source, err := frontier.OpenMigrationSource(params)
			if err != nil {
				t.Fatal(err)
			}
			source.SetProtection(q.options.Policy)
			defer source.Close()
			target, err := queue.NewCrawlQueue(queue.CrawlQueueParams{Path: filepath.Join(root, "requests"), CrawlID: "original-run", MaxAttempts: 5, AcceptFrontierGenerations: true})
			if err != nil {
				t.Fatal(err)
			}
			defer target.(io.Closer).Close()
			target.(interface{ SetProtection(*protection.Policy) }).SetProtection(q.options.Policy)
			injected := errors.New("interrupted before operation cursor commit")
			if err = q.RestoreLegacyWork(ctx, "restore-job", source, target, "", true, func(string, int64) error { return injected }); !errors.Is(err, injected) {
				t.Fatal(err)
			}
			var restored int64
			checkpoint := func(_ string, n int64) error { restored += n; return nil }
			// Replay the uncheckpointed page: frontier ownership and saved queue
			// outputs must both survive without another delivery or lost outbox.
			if err = q.RestoreLegacyWork(ctx, "restore-job", source, target, "", true, checkpoint); err != nil {
				t.Fatal(err)
			}
			if restored != int64(2*shards) {
				t.Fatal("delivery loss", restored)
			}
			failed, err := target.(queue.Recovery).Failed(0, 128)
			if err != nil || len(failed) != shards {
				t.Fatal("failures changed", failed, err)
			}
			restored = 0
			if err = q.RestoreLegacyWork(ctx, "restore-job", source, target, "", false, checkpoint); err != nil {
				t.Fatal(err)
			}
			if restored != int64(shards) {
				t.Fatal("fresh work loss", restored)
			}
			// Replaying a completed fresh pass must not duplicate staged work.
			if err = q.RestoreLegacyWork(ctx, "restore-job", source, target, "", false, checkpoint); err != nil {
				t.Fatal(err)
			}
			count, err := source.DeferredCount(ctx)
			if err != nil || count != int64(shards) {
				t.Fatal("fresh replay duplicated work", count, err)
			}
			if err = target.Start(); err != nil {
				t.Fatal(err)
			}
			for n := 0; n < shards; n++ {
				select {
				case input := <-target.GetChannel():
					if input.Attempts != 3 {
						t.Fatal("retry count changed", input.Attempts)
					}
					outputs, saved, err := target.(queue.OutputStore).LoadOutputs(input)
					if err != nil || !saved || len(outputs) != 1 {
						t.Fatal("saved response lost", outputs, saved, err)
					}
					again, found, err := target.(queue.OutputStore).LoadOutputs(input)
					if err != nil || !found || !reflect.DeepEqual(outputs, again) {
						t.Fatal("replay changed output", err)
					}
					if err = target.EndTransaction(input, true); err != nil {
						t.Fatal(err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("restored delivery unavailable")
				}
			}
		})
	}
}
