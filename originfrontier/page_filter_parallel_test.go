package originfrontier

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestParallelHistoricalLookupsPreserveEveryDecisionAndInputPosition(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	input := NativeEffects{AccountURLs: true, Identity: "historical"}
	var puts []readyCommand
	for i := 0; i < 120; i++ {
		uri := fmt.Sprintf("https://fixture.test/%d", i)
		puts = append(puts, readyCommand{work: Work{URL: uri, Depth: i, Hops: i % 7, Extra: `{"integer":18446744073709551615}`}})
		if i%5 == 0 {
			continue
		}
		input.Edges = append(input.Edges, report.URL{URI: uri})
		if i%3 == 0 {
			input.Visited = append(input.Visited, uri)
		}
	}
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	// Retain legacy hash-only semantics and fail closed on inconsistent receipts.
	for i, uri := range []string{"https://fixture.test/legacy", "https://fixture.test/corrupt"} {
		row := nativeURLReceipt{ID: uint64(1000 + i), Host: "fixture.test", Responded: true}
		if i == 1 {
			row.URI = uri
			row.Host = "wrong.test"
		}
		raw, _ := json.Marshal(row)
		if err = s.submit(ctx, spineRequest{apply: func(_ *spineView, b *pebble.Batch) error { return b.Set(nativeURLKey(uri), raw, nil) }}).err; err != nil {
			t.Fatal(err)
		}
		puts = append(puts, readyCommand{work: Work{URL: uri}})
	}
	puts = append(puts, readyCommand{work: Work{URL: "://invalid"}}, readyCommand{work: Work{URL: "https://fixture.test/9"}, explicit: true}, readyCommand{work: Work{URL: "https://fixture.test/18"}, persisted: true})
	original := append([]readyCommand(nil), puts...)
	view, err := s.acquireSpineView(true)
	if err != nil {
		t.Fatal(err)
	}
	defer view.reader.release()
	q := &PagedQueue{}
	for _, cancelled := range []bool{false, true} {
		lookupCtx, cancel := context.WithCancel(ctx)
		if cancelled {
			cancel()
		}
		expected := q.lookupNativeHistoryBatch(lookupCtx, view, puts, 1)
		for _, workers := range []int{0, 2, 4, 99} {
			got := q.lookupNativeHistoryBatch(lookupCtx, view, puts, workers)
			if len(got) != len(expected) {
				t.Fatal("lost input positions")
			}
			for i := range got {
				errorText := func(err error) string {
					if err == nil {
						return ""
					}
					return err.Error()
				}
				if got[i].keep != expected[i].keep || got[i].visited != expected[i].visited || errorText(got[i].err) != errorText(expected[i].err) {
					t.Fatal("parallel lookup changed eligibility/order", cancelled, workers, i, got[i], expected[i])
				}
			}
		}
		cancel()
	}
	if !reflect.DeepEqual(puts, original) {
		t.Fatal("lookup mutated worker input")
	}
}
