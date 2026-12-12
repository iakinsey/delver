package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

func TestReceiptPreparationRunsThroughOwnedMigrationAndReopensEveryShard(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			q, ledger, _ := receiptExportFixture(t, shards, 2050)
			ctx := context.Background()
			var calls int
			if err := q.PrepareReceiptCache(ctx, func(node int, n uint64) error {
				if node < 0 || node >= shards || n > 2050 {
					t.Fatal("invalid preparation progress", node, n)
				}
				calls++
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if calls < shards {
				t.Fatal("preparation did not report shard progress")
			}
			options := q.options
			root := filepath.Dir(options.Layout.Shards[0].Path)
			if err := q.Close(); err != nil {
				t.Fatal(err)
			}
			cores := make([]*Core, shards)
			for i := range cores {
				cores[i] = NewCore()
			}
			q, err := OpenSpineCaptureQueue(ctx, root, options, cores)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			if err := q.BindReportProjection(ledger); err != nil {
				t.Fatal(err)
			}
			if got := q.Performance()["native_cold_active_shards"]; got != int64(shards) {
				t.Fatal("migration cache did not load on ordinary reopen", got, shards)
			}
			if err := q.PrepareReceiptCache(ctx, func(int, uint64) error {
				t.Fatal("valid cache was rebuilt instead of reused")
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			reader, err := q.OpenURLReceiptSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			count := 0
			for {
				rows, done, err := reader.Next(ctx, 128)
				if err != nil {
					t.Fatal(err)
				}
				count += len(rows)
				if done {
					break
				}
			}
			if count != 2050 {
				t.Fatal("preparation changed native receipt state", count)
			}
		})
	}
}

func TestReceiptPreparationCancellationAndChangedSourceCannotSeal(t *testing.T) {
	for _, mode := range []string{"cancel", "source", "policy"} {
		t.Run(mode, func(t *testing.T) {
			q, _, _ := receiptExportFixture(t, 1, 300)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			changed := false
			err := q.PrepareReceiptCache(ctx, func(_ int, scanned uint64) error {
				if scanned < 128 || changed {
					return nil
				}
				changed = true
				switch mode {
				case "cancel":
					cancel()
				case "source":
					_, err := q.backends[0].(*SpinePageBackend).Store.CommitEffects(context.Background(), NativeEffects{Identity: "during-preparation", AccountURLs: true, Edges: []report.URL{{URI: "http://new-source.test/"}}})
					return err
				case "policy":
					_, err := q.options.Policy.Trigger("http://new-block.test/", "synthetic", "crawl", "run", 0)
					if !errors.Is(err, protection.ErrBlocked) {
						return fmt.Errorf("expected synthetic protection block: %v", err)
					}
				}
				return nil
			})
			if !changed || err == nil {
				t.Fatal("inconsistent source was certified", mode, changed, err)
			}
			if mode == "source" && !strings.Contains(err.Error(), "source changed") {
				t.Fatal("wrong source generation fence", err)
			}
			s := q.backends[0].(*SpinePageBackend).Store
			if _, err := os.Stat(s.coldRoot); !os.IsNotExist(err) {
				t.Fatal("incomplete preparation left an untracked derived copy", err)
			}
			if err := q.PrepareReceiptCache(context.Background(), nil); err != nil {
				t.Fatal("interrupted preparation could not resume", err)
			}
			counts, err := s.readURLCounts(context.Background(), "")
			want := uint64(300)
			if mode == "source" {
				want++
			}
			if err != nil || counts.Known != want {
				t.Fatal("preparation lost authoritative source state", counts, err)
			}
		})
	}
}
