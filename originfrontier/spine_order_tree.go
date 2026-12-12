package originfrontier

import (
	"bytes"
	"hash/maphash"
)

// Per-origin order keys are fixed-width, unlike the URL/evidence directories.
// A persistent treap keeps two small nodes per pending reference rather than
// two general radix paths and boxed copies of its complete page metadata.
// Readers retain immutable roots; random heap priorities affect shape only,
// never traversal ordering or durable identities.
type spineOrderTree struct {
	root  *spineOrderNode
	seed  maphash.Seed
	count int
}
type spineOrderNode struct {
	left, right *spineOrderNode
	value       *SpinePage
	priority    uint64
	key         [22]byte
}

func newSpineOrderTree() *spineOrderTree { return &spineOrderTree{seed: maphash.MakeSeed()} }
func (t *spineOrderTree) Len() int       { return t.count }
func (t *spineOrderTree) insert(key []byte, value *SpinePage) *spineOrderTree {
	var fixed [22]byte
	if len(key) != len(fixed) {
		panic("invalid native scheduling key width")
	}
	copy(fixed[:], key)
	root, added := insertSpineOrder(t.root, &spineOrderNode{key: fixed, value: value, priority: maphash.Bytes(t.seed, key)})
	next := *t
	next.root = root
	if added {
		next.count++
	}
	return &next
}
func insertSpineOrder(root, item *spineOrderNode) (*spineOrderNode, bool) {
	if root == nil {
		return item, true
	}
	next := *root
	order := bytes.Compare(item.key[:], root.key[:])
	if order == 0 {
		next.value = item.value
		return &next, false
	}
	var added bool
	if order < 0 {
		next.left, added = insertSpineOrder(root.left, item)
		if next.left.priority < next.priority {
			pivot := *next.left
			next.left = pivot.right
			pivot.right = &next
			return &pivot, added
		}
	} else {
		next.right, added = insertSpineOrder(root.right, item)
		if next.right.priority < next.priority {
			pivot := *next.right
			next.right = pivot.left
			pivot.left = &next
			return &pivot, added
		}
	}
	return &next, added
}
func mergeSpineOrder(left, right *spineOrderNode) *spineOrderNode {
	if left == nil {
		return right
	}
	if right == nil {
		return left
	}
	if left.priority < right.priority {
		next := *left
		next.right = mergeSpineOrder(left.right, right)
		return &next
	}
	next := *right
	next.left = mergeSpineOrder(left, right.left)
	return &next
}
func deleteSpineOrder(root *spineOrderNode, key []byte) (*spineOrderNode, bool) {
	if root == nil {
		return nil, false
	}
	order := bytes.Compare(key, root.key[:])
	if order == 0 {
		return mergeSpineOrder(root.left, root.right), true
	}
	next := *root
	var removed bool
	if order < 0 {
		next.left, removed = deleteSpineOrder(root.left, key)
	} else {
		next.right, removed = deleteSpineOrder(root.right, key)
	}
	if !removed {
		return root, false
	}
	return &next, true
}
func (t *spineOrderTree) remove(key []byte) *spineOrderTree {
	root, removed := deleteSpineOrder(t.root, key)
	if !removed {
		return t
	}
	next := *t
	next.root, next.count = root, t.count-1
	return &next
}
func (t *spineOrderTree) firstClass(class int) *SpinePage {
	var found *spineOrderNode
	for node := t.root; node != nil; {
		if int(node.key[0]) >= class {
			found = node
			node = node.left
		} else {
			node = node.right
		}
	}
	if found == nil || int(found.key[0]) != class {
		return nil
	}
	return found.value
}

type spineOrderIterator struct{ stack []*spineOrderNode }

func (t *spineOrderTree) seek(key []byte) *spineOrderIterator {
	it := &spineOrderIterator{}
	for node := t.root; node != nil; {
		if bytes.Compare(node.key[:], key) >= 0 {
			it.stack = append(it.stack, node)
			node = node.left
		} else {
			node = node.right
		}
	}
	return it
}
func (it *spineOrderIterator) next() ([]byte, *SpinePage, bool) {
	if len(it.stack) == 0 {
		return nil, nil, false
	}
	node := it.stack[len(it.stack)-1]
	it.stack = it.stack[:len(it.stack)-1]
	for right := node.right; right != nil; right = right.left {
		it.stack = append(it.stack, right)
	}
	return node.key[:], node.value, true
}
