package frontiercodec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadViewIsConsistentAndDoesNotHoldWriterLock(t *testing.T) {
	for _, kind := range []string{"badger", "pebble", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			m, err := NewManifest(kind, strings.Repeat("a", 64), 1, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			s, err := Create(filepath.Join(t.TempDir(), "db"), m)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			owner := m.Owners[0]
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err = s.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("key"), []byte("old")}}}); err != nil {
				t.Fatal(err)
			}
			err = s.WithReadView(ctx, owner, func(v Reader) error {
				done := make(chan error, 1)
				go func() {
					done <- s.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("key"), []byte("new")}}, {Record: Record{[]byte("later"), []byte("value")}}})
				}()
				select {
				case err := <-done:
					if err != nil {
						return err
					}
				case <-ctx.Done():
					return ctx.Err()
				}
				raw, err := v.Get(ctx, []byte("key"))
				if err != nil {
					return err
				}
				if string(raw) != "old" {
					t.Fatalf("mixed committed versions: %q", raw)
				}
				rows, err := v.Scan(ctx, nil, nil, 128)
				if err != nil {
					return err
				}
				if len(rows) != 1 || string(rows[0].Value) != "old" {
					t.Fatalf("inconsistent range: %+v", rows)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.WithReadView(ctx, owner, func(v Reader) error {
				raw, err := v.Get(ctx, []byte("key"))
				if string(raw) != "new" {
					t.Fatalf("new view has stale contents %q", raw)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			next, _, err := s.MoveShard(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.WithReadView(ctx, owner, func(Reader) error { return nil }); err != ErrStaleOwner {
				t.Fatalf("old reader owner accepted: %v", err)
			}
			if err = s.WithReadView(ctx, next, func(Reader) error { return nil }); err != nil {
				t.Fatal(err)
			}
		})
	}
}
