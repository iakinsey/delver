package frontiercodec

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type selectionReadCount struct {
	Engine
	rows atomic.Int64
}
type selectionCountView struct {
	ReadView
	counter *atomic.Int64
}

func (e *selectionReadCount) ReadView(ctx context.Context) (ReadView, error) {
	v, err := e.Engine.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return &selectionCountView{v, &e.rows}, nil
}
func (v *selectionCountView) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	rows, err := v.ReadView.Scan(ctx, prefix, after, limit)
	v.counter.Add(int64(len(rows)))
	return rows, err
}
func TestStreamingHeadMergeMatchesFullPagesAcrossShards(t *testing.T) {
	for _, shards := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(shards), func(t *testing.T) {
			l, _ := selectionFixture(t, "badger", shards, 900)
			for _, strategy := range []string{"b", "d", "h"} {
				for _, wanted := range []int{1, 7, 24, 128} {
					cursor, err := l.StartHeadScan(0, strategy)
					if err != nil {
						t.Fatal(err)
					}
					admit := func(origin string) bool { return strings.Contains(origin, "sibling-1.") }
					for pass := 0; pass < 901; pass++ {
						legacy, err := l.selectHeadPassPage(context.Background(), cursor, wanted, admit, 128)
						if err != nil {
							t.Fatal(err)
						}
						got, err := l.SelectHeadPass(context.Background(), cursor, wanted, admit)
						if err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(legacy.Heads, got.Heads) || legacy.Examined != got.Examined || !reflect.DeepEqual(legacy.Next, got.Next) {
							t.Fatalf("%s wanted%d pass%d changed ordering or cursor", strategy, wanted, pass)
						}
						if got.End && !legacy.End {
							t.Fatal("streaming merge ended early")
						}
						cursor = got.Next
						if got.End {
							break
						}
						if pass == 900 {
							t.Fatal("merge failed to finish")
						}
					}
				}
			}
		})
	}
}
func TestStreamingHeadMergeDoesNotRead128RowsPerShardForOneCandidate(t *testing.T) {
	l, _ := selectionFixture(t, "badger", 8, 1200)
	var counters []*selectionReadCount
	for _, shard := range l.shards {
		c := &selectionReadCount{Engine: shard.engine}
		shard.engine = c
		counters = append(counters, c)
	}
	cursor, err := l.StartHeadScan(0, "b")
	if err != nil {
		t.Fatal(err)
	}
	got, err := l.SelectHeadPass(context.Background(), cursor, 1, func(string) bool { return true })
	if err != nil || len(got.Heads) != 1 || got.Heads[0].Head.ID != 1 {
		t.Fatal(got, err)
	}
	total := int64(0)
	for _, c := range counters {
		total += c.rows.Load()
	}
	if total > 32 {
		t.Fatal("overread for one candidate", total)
	}
}
