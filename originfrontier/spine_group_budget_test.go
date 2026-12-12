package originfrontier

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestNativeGroupingPreservesSeparateWorkAndMetadataBudgets(t *testing.T) {
	for _, counts := range [][2]int{{1, 128}, {32, 1}, {128, 1}, {128, 128}} {
		t.Run(fmt.Sprint(counts), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
			if e != nil {
				t.Fatal(e)
			}
			defer s.Close()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			held := make(chan spineResult, 1)
			go func() {
				held <- s.submit(ctx, spineRequest{apply: func(*spineView, *pebble.Batch) error { close(entered); <-release; return nil }})
			}()
			<-entered
			commits := 0
			s.commitBatch = func(b *pebble.Batch) error { commits++; return b.Commit(pebble.Sync) }
			done := make(chan error, 5)
			for i := 0; i < 5; i++ {
				go func(i int) {
					input := NativeEffects{Identity: fmt.Sprint("analysis-", i)}
					for j := 0; j < counts[0]; j++ {
						input.Work = append(input.Work, Work{URL: fmt.Sprintf("http://site.test/%d/%d", i, j), Site: "site.test", Origin: "http://site.test"})
					}
					for j := 0; j < counts[1]; j++ {
						input.Edges = append(input.Edges, report.URL{URI: fmt.Sprintf("http://site.test/%d/%d", i, j), Origin: "http://source.test/"})
					}
					_, e := s.CommitEffects(ctx, input)
					done <- e
				}(i)
			}
			deadline := time.Now().Add(2 * time.Second)
			for len(s.writes) != 5 {
				if time.Now().After(deadline) {
					t.Fatal("input did not reach owner")
				}
				time.Sleep(time.Millisecond)
			}
			unblock()
			if r := <-held; r.err != nil {
				t.Fatal(r.err)
			}
			for i := 0; i < 5; i++ {
				if e = <-done; e != nil {
					t.Fatal(e)
				}
			}
			limit := min(nativeCommitWorkBudget/counts[0], 512/counts[1])
			groups := (5 + limit - 1) / limit
			if commits != 1+groups {
				t.Fatal("incorrect independent work/metadata commit bounds", commits, groups)
			}
			if members := s.nativeGroupMembers.Load(); members != int64(5-groups) {
				t.Fatal("incorrect bounded group", members)
			}
			if pending, _, _, _ := s.Counts(); pending != uint64(5*counts[0]) {
				t.Fatal("lost grouped work", pending)
			}
			rows, e := s.ReportEffects(ctx, 0, 128)
			if e != nil || len(rows) != 5 {
				t.Fatal(len(rows), e)
			}
		})
	}
}
