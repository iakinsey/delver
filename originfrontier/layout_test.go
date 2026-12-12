package originfrontier

import (
	"path/filepath"
	"testing"
)

func TestPhysicalLayoutsPreserveVirtualOwnershipAndBudget(t *testing.T) {
	for _, n := range []int{1, 2, 4, 8} {
		l, err := NewLayout(t.TempDir(), n)
		if err != nil {
			t.Fatal(err)
		}
		total := 0
		for i := range l.Shards {
			total += l.CacheMiB / len(l.Shards)
			for _, b := range l.Buckets(i) {
				if int(l.Owners[b]) != i {
					t.Fatal("bucket ownership mismatch")
				}
			}
		}
		if total != 64 {
			t.Fatal("cache multiplied with shard count")
		}
		for _, site := range []string{"fixture.test", "other.test", "service.onion"} {
			if l.Owner(site) != readyBucket(site, n) {
				t.Fatal("unstable virtual partition")
			}
		}
		path := filepath.Join(t.TempDir(), "ownership.json")
		if err = WriteLayout(path, l); err != nil {
			t.Fatal(err)
		}
		got, err := ReadLayout(path)
		if err != nil {
			t.Fatal(err)
		}
		moved, err := got.Moved(got.Revision, got.Shards[0].ID, filepath.Join(t.TempDir(), "moved.sqlite"), "replacement-token")
		if err != nil {
			t.Fatal(err)
		}
		for i, b := range moved.Owners {
			if b != l.Owners[i] {
				t.Fatal("physical move changed virtual ownership")
			}
		}
		if _, err = moved.Moved(got.Revision, moved.Shards[0].ID, moved.Shards[0].Path, "another-token"); err == nil {
			t.Fatal("stale manifest update accepted")
		}
	}
}
