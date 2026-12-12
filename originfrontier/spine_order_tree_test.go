package originfrontier

import (
	"bytes"
	"context"
	"math/rand"
	"path/filepath"
	"testing"

	radix "github.com/hashicorp/go-immutable-radix"
)

func TestSpineCompactOrderMatchesRadixAndPreservesOldReaders(t *testing.T) {
	random := rand.New(rand.NewSource(884))
	tree := newSpineOrderTree()
	reference := radix.New()
	type snapshot struct {
		tree      *spineOrderTree
		reference *radix.Tree
	}
	var snapshots []snapshot
	for n := 0; n < 12000; n++ {
		page := &SpinePage{Sequence: uint64(random.Intn(2048) + 1), Ref: random.Intn(4), Depth: random.Intn(12), ReadyAt: int64(random.Intn(5)), Repeated: random.Intn(2) == 0}
		key := spineOrder(*page, false)
		if n%3 == 0 {
			tree = tree.remove(key)
			reference, _, _ = reference.Delete(key)
		} else {
			tree = tree.insert(key, page)
			reference, _, _ = reference.Insert(key, page)
		}
		if n%1000 == 0 {
			snapshots = append(snapshots, snapshot{tree, reference})
		}
	}
	snapshots = append(snapshots, snapshot{tree, reference})
	for _, saved := range snapshots {
		if saved.tree.Len() != saved.reference.Len() {
			t.Fatal("count changed", saved.tree.Len(), saved.reference.Len())
		}
		for _, start := range [][]byte{nil, {0}, {1}, {1, 0, 0, 0, 0, 0, 0, 0, 1}, {2}} {
			it := saved.tree.seek(start)
			old := saved.reference.Root().Iterator()
			old.SeekLowerBound(start)
			for {
				key, value, found := it.next()
				oldKey, oldValue, had := old.Next()
				if found != had {
					t.Fatal("iterator completeness changed")
				}
				if !found {
					break
				}
				if !bytes.Equal(key, oldKey) || value != oldValue.(*SpinePage) {
					t.Fatal("traversal order or value changed")
				}
			}
		}
		for class := 0; class < 2; class++ {
			old := saved.reference.Root().Iterator()
			old.SeekPrefix([]byte{byte(class)})
			_, value, found := old.Next()
			got := saved.tree.firstClass(class)
			if found && got != value.(*SpinePage) || !found && got != nil {
				t.Fatal("priority-class head changed")
			}
		}
	}
}

func TestSpineCompactCompletionPreservesPublishedReferenceSlices(t *testing.T) {
	policy, root := pageQueueFixture(t)
	store, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pages, err := store.Append(context.Background(), "two-depths", []Work{
		{URL: "http://site.test/a", Origin: "http://site.test", Site: "site.test", Depth: 0},
		{URL: "http://site.test/b", Origin: "http://site.test", Site: "site.test", Depth: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	before := store.view.Load()
	value, _ := before.Origins.Get([]byte("http://site.test"))
	oldHead, found := spineOriginHead(value.(spineOrigin), BreadthFirst, 0)
	if !found || oldHead.Depth != 0 || pageSlotDone(oldHead.Completed, 0) {
		t.Fatal("invalid initial head", oldHead)
	}
	if err = store.Complete(context.Background(), pages[0].Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	value, _ = before.Origins.Get([]byte("http://site.test"))
	oldHead, found = spineOriginHead(value.(spineOrigin), BreadthFirst, 0)
	if !found || oldHead.Depth != 0 || pageSlotDone(oldHead.Completed, 0) {
		t.Fatal("completion mutated an older reader", oldHead)
	}
	value, _ = before.Pages.Get(spineKey('h', pages[0].Sequence))
	oldPage := value.(SpinePage)
	if pageSlotDone(oldPage.Completed, 0) || pageSlotDone(oldPage.Refs[0].Completed, 0) {
		t.Fatal("completion mutated a published header slice")
	}
	value, _ = store.view.Load().Origins.Get([]byte("http://site.test"))
	newHead, found := spineOriginHead(value.(spineOrigin), BreadthFirst, 0)
	if !found || newHead.Depth != 1 || !pageSlotDone(newHead.Completed, 0) {
		t.Fatal("completion did not advance the new view", newHead)
	}
}

func TestSpineCompactOrderDeleteAndReplaceAreImmutable(t *testing.T) {
	root := newSpineOrderTree()
	page := &SpinePage{Sequence: 10, Count: 1}
	key := spineOrder(*page, false)
	inserted := root.insert(key, page)
	replacement := &SpinePage{Sequence: 10, Count: 2}
	replaced := inserted.insert(key, replacement)
	removed := replaced.remove(key)
	if root.Len() != 0 || inserted.Len() != 1 || inserted.firstClass(0) != page || replaced.Len() != 1 || replaced.firstClass(0) != replacement || removed.Len() != 0 {
		t.Fatal("mutation changed a prior immutable view")
	}
	if removed.remove(key) != removed {
		t.Fatal("absent deletion allocated a new view")
	}
}
