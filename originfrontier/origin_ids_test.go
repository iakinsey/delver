package originfrontier

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
)

func TestOriginIDsArePartitionedByVirtualBucketNotPhysicalOwner(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	for _, n := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			root := t.TempDir()
			layout, err := NewLayout(root, n)
			if err != nil {
				t.Fatal(err)
			}
			stores := make([]*OriginStore, n)
			for i, physical := range layout.Shards {
				stores[i], err = OpenOriginStore(ctx, physical.Path, physical.Token, layout.Buckets(i), 64/n, policy)
				if err != nil {
					t.Fatal(err)
				}
				defer stores[i].Close()
			}
			seen := map[uint64]bool{}
			for i := 0; i < 128; i++ {
				site := fmt.Sprintf("s%d.test", i)
				bucket := readyBucket(site, 4096)
				owner := layout.Owner(site)
				rows, err := stores[owner].Offer(ctx, []Work{{URL: "http://" + site + "/", Origin: "http://" + site, Site: site}})
				if err != nil {
					t.Fatal(err)
				}
				id := rows[0].ID
				if id < nativeIDBase || (id-nativeIDBase)>>50 != uint64(bucket) || seen[id] {
					t.Fatal("invalid/colliding bucket ID", id, bucket)
				}
				seen[id] = true
			}
		})
	}
}
func TestOriginIDAllocationRollsBackWithInsertionAndPreservesImports(t *testing.T) {
	s, _, path := originTestStore(t)
	ctx := context.Background()
	site := "fixture.test"
	bucket := readyBucket(site, 4096)
	sentinel := errors.New("insertion failed")
	if err := s.mutate(ctx, func(tx *sql.Tx) error {
		_, err := allocateOriginID(ctx, tx, bucket)
		if err != nil {
			return err
		}
		return sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	rows, err := s.Offer(ctx, []Work{{URL: "http://fixture.test/first", Origin: "http://fixture.test", Site: site}})
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].ID != nativeIDBase+(uint64(bucket)<<50)+1 {
		t.Fatal("allocation escaped failed transaction", rows)
	}
	imported, err := s.Offer(ctx, []Work{{ID: 37, URL: "http://fixture.test/imported", Origin: "http://fixture.test", Site: site}})
	if err != nil || imported[0].ID != 37 {
		t.Fatal(imported, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenOriginStore(ctx, filepath.Clean(path), s.token, allTestBuckets(), 4, s.policy)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	next, err := reopened.Offer(ctx, []Work{{URL: "http://fixture.test/next", Origin: "http://fixture.test", Site: site}})
	if err != nil || next[0].ID != rows[0].ID+1 {
		t.Fatal(next, err)
	}
}
func allTestBuckets() []int {
	a := make([]int, 4096)
	for i := range a {
		a[i] = i
	}
	return a
}
