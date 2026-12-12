package originfrontier

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func TestCombinedAccountingMatchesSequentialFactsAndTransitionPositions(t *testing.T) {
	const a = "http://a.test/page"
	record := &report.SavedRecord{URI: a}
	cases := []NativeEffects{
		{Edges: []report.URL{{URI: a}}},
		{Record: record},
		{Record: record, Visited: []string{a}},
		{Record: record, Edges: []report.URL{{URI: a}}, Visited: []string{a}},
		{Record: record, Edges: []report.URL{{URI: a}, {URI: a}}, Visited: []string{a, a}},
		{Record: record, Visited: []string{"HTTP://A.TEST:80/page#fragment"}},
		{Record: record, Edges: []report.URL{{URI: "HTTP://A.TEST:80/page#fragment"}}},
		{Record: record, Visited: []string{"http://b.test/other"}},
		{Record: record, Edges: []report.URL{{URI: "http://b.test/other"}}},
	}
	ctx := context.Background()
	for seed := 0; seed < 5; seed++ {
		for n, input := range cases {
			t.Run(fmt.Sprintf("seed-%d/case-%d", seed, n), func(t *testing.T) {
				_, policy, _ := originTestStore(t)
				store, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				if seed > 0 {
					observation := nativeURLObservation{URI: a, Responded: seed == 2 || seed == 4, TerminalSeen: seed == 3 || seed == 4}
					if err = store.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
						return store.prepareURLObservationsAt(v, b, []nativeURLObservation{observation}, 5, nil)
					}}).err; err != nil {
						t.Fatal(err)
					}
				}
				var sequential []nativeURLObservation
				for _, edge := range input.Edges {
					sequential = append(sequential, nativeURLObservation{URI: edge.URI})
				}
				for _, uri := range input.Visited {
					sequential = append(sequential, nativeURLObservation{URI: uri, Responded: true})
				}
				if input.Record != nil {
					sequential = append(sequential, nativeURLObservation{URI: input.Record.URI, TerminalSeen: true})
				}
				type result struct {
					values  map[string][]byte
					changes []report.URLTransition
				}
				prepare := func(observations []nativeURLObservation) result {
					t.Helper()
					v, e := store.acquireView()
					if e != nil {
						t.Fatal(e)
					}
					defer v.reader.release()
					copy := *v
					copy.accountingWrites = nil
					batch := store.db.NewBatch()
					defer batch.Close()
					out := result{values: map[string][]byte{}}
					if e = store.prepareURLObservationsAt(&copy, batch, observations, 7, func(c report.URLTransition) { out.changes = append(out.changes, c) }); e != nil {
						t.Fatal(e)
					}
					reader := batch.Reader()
					for {
						_, key, value, ok, e := reader.Next()
						if e != nil {
							t.Fatal(e)
						}
						if !ok {
							break
						}
						out.values[string(key)] = bytes.Clone(value)
					}
					return out
				}
				before, after := prepare(sequential), prepare(nativeAccountingObservations(input))
				if !reflect.DeepEqual(before, after) {
					t.Fatal("combined preparation changed durable values or report transition positions", before.changes, after.changes)
				}
			})
		}
	}
}
