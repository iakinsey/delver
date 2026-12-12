package originfrontier

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestClosedArchiveRequiresSettledOwnersAndPreservesReceipts(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			ctx := context.Background()
			q, _, expected := receiptExportFixture(t, shards)
			original := *q.options.Layout
			root := filepath.Dir(original.Shards[0].Path)
			target := filepath.Join(filepath.Dir(root), "retired-native")
			if _, e := RetireClosedSpineLayout(ctx, root, target, "operation"); e == nil {
				t.Fatal("retirement bypassed an active database lock")
			}
			if _, e := os.Stat(filepath.Join(root, "retirement.json")); !os.IsNotExist(e) {
				t.Fatal("failed retirement changed the active source", e)
			}
			if e := q.Close(); e != nil {
				t.Fatal(e)
			}
			moved, e := RetireClosedSpineLayout(ctx, root, target, "operation")
			if e != nil {
				t.Fatal(e)
			}
			if _, e = os.Stat(root); !os.IsNotExist(e) {
				t.Fatal("source remained after retirement", e)
			}
			for n, shard := range moved.Shards {
				if shard.ID != original.Shards[n].ID || shard.Token != original.Shards[n].Token || filepath.Dir(shard.Path) != target {
					t.Fatal("archive changed ownership", shard)
				}
			}
			// Simulate the recoverable filesystem boundary: directories moved,
			// ownership manifest publication not yet committed.
			if e = WriteLayout(filepath.Join(target, "ownership.json"), original); e != nil {
				t.Fatal(e)
			}
			again, e := RetireClosedSpineLayout(ctx, root, target, "operation")
			if e != nil || !reflect.DeepEqual(moved, again) {
				t.Fatal("archive failed rename-boundary recovery", e)
			}
			if _, e = RetireClosedSpineLayout(ctx, root, target, "different-operation"); e == nil {
				t.Fatal("archive accepted another operation identity")
			}
			options := q.options
			options.Key = target
			options.Layout = nil
			if ordinary, e := OpenSpineQueue(ctx, target, options, shards); e == nil {
				ordinary.Close()
				t.Fatal("archive accepted an ordinary worker owner")
			}
			restored, e := OpenSpineArchiveQueue(ctx, target, options, shards)
			if e != nil {
				t.Fatal(e)
			}
			defer restored.Close()
			reader, e := restored.OpenURLReceiptSnapshot(ctx)
			if e != nil {
				t.Fatal(e)
			}
			defer reader.Close()
			var count int
			for {
				rows, done, e := reader.Next(ctx, 128)
				if e != nil {
					t.Fatal(e)
				}
				count += len(rows)
				if done {
					break
				}
			}
			if count != len(expected) {
				t.Fatal("archive lost scheduling receipts", count, len(expected))
			}
		})
	}
}
