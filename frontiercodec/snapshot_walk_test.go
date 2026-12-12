package frontiercodec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

type scanOnlyEngine struct{ Engine }

func TestSnapshotWalkMatchesPagedProofAndRetainsOwnedDeliveryBytes(t *testing.T) {
	for _, kind := range []string{"badger", "pebble"} {
		t.Run(kind, func(t *testing.T) {
			e, err := openEngine(kind, filepath.Join(t.TempDir(), "db"), 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			ctx := context.Background()
			for start := 0; start < 513; start += 8 {
				var rows []Mutation
				for i := start; i < min(start+8, 513); i++ {
					rows = append(rows, Mutation{Record: Record{[]byte(fmt.Sprintf("%04d", i)), bytes.Repeat([]byte{byte(i)}, i*16)}})
				}
				if err := e.Commit(ctx, rows); err != nil {
					t.Fatal(err)
				}
			}
			var reference, got []Record
			expected, err := Walk(ctx, scanOnlyEngine{e}, func(rows []Record) error { reference = append(reference, rows...); return nil })
			if err != nil {
				t.Fatal(err)
			}
			proof, err := Walk(ctx, e, func(rows []Record) error {
				if len(rows) > 128 {
					t.Fatal("unbounded page")
				}
				got = append(got, rows...)
				return nil
			})
			if err != nil || proof != expected || !reflect.DeepEqual(reference, got) {
				t.Fatal("stream differs from paged walk", proof, expected, err)
			}
			noCopy, err := Walk(ctx, e, nil)
			if err != nil || noCopy != expected {
				t.Fatal("hash-only differs", noCopy, expected, err)
			}
			// A changed live database must not change the snapshot being copied.
			count := int64(0)
			pinned, err := Walk(ctx, e, func(rows []Record) error {
				if count == 0 {
					if err := e.Commit(ctx, []Mutation{{Record: Record{[]byte("9999"), []byte("new")}}}); err != nil {
						return err
					}
				}
				count += int64(len(rows))
				return nil
			})
			if err != nil || pinned != expected || count != 513 {
				t.Fatal("snapshot mixed versions", pinned, expected, err)
			}
			stop := errors.New("synthetic destination failure")
			if _, err = Walk(ctx, e, func([]Record) error { return stop }); !errors.Is(err, stop) {
				t.Fatal("destination failure hidden", err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if _, err = Walk(cancelled, e, nil); !errors.Is(err, context.Canceled) {
				t.Fatal("cancellation ignored", err)
			}
			cancelled, cancel = context.WithCancel(ctx)
			if _, err = Walk(cancelled, e, func([]Record) error { cancel(); return nil }); !errors.Is(err, context.Canceled) {
				t.Fatal("callback cancellation ignored", err)
			}
		})
	}
}
