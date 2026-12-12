package frontier

import (
	"bytes"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"math"
)

// Compressed binary radix nodes are addressed directly. Superseded/deleted
// index keys are never visited during lookup. Min contains a current key,
// so deleting a leaf also removes its copies from ancestors.
type catalogOrderNode struct {
	Min      []byte
	Value    uint64
	Bit      int
	Child    [2]uint64
	At       int64 `json:"at,omitempty"`
	Earliest int64 `json:"earliest,omitempty"`
}

func orderBit(key []byte, bit int) int {
	index, offset := bit/9, bit%9
	if index >= len(key) {
		return 0
	}
	if offset == 0 {
		return 1
	}
	return int(key[index] >> uint(8-offset) & 1)
}
func orderDifference(a, b []byte) int {
	for n := 0; n < 9*(max(len(a), len(b))+1); n++ {
		if orderBit(a, n) != orderBit(b, n) {
			return n
		}
	}
	return -1
}
func orderNode(tx *badger.Txn, id uint64) (catalogOrderNode, error) {
	var n catalogOrderNode
	err := catalogRead(tx, catalogID("mc/order/node/", id), &n)
	return n, err
}
func orderAllocate(tx *badger.Txn, n catalogOrderNode) (uint64, error) {
	var next uint64
	if err := catalogRead(tx, []byte("mc/order/next"), &next); err != nil && err != badger.ErrKeyNotFound {
		return 0, err
	}
	if next == ^uint64(0) {
		return 0, fmt.Errorf("ordered node IDs exhausted")
	}
	next++
	if err := catalogWrite(tx, []byte("mc/order/next"), next); err != nil {
		return 0, err
	}
	return next, catalogWrite(tx, catalogID("mc/order/node/", next), n)
}
func orderBounds(tx *badger.Txn, n *catalogOrderNode) error {
	left, err := orderNode(tx, n.Child[0])
	if err != nil {
		return err
	}
	n.Min, n.Value = left.Min, left.Value
	n.At, n.Earliest = left.At, left.Earliest
	if n.Earliest != 0 {
		right, err := orderNode(tx, n.Child[1])
		if err != nil {
			return err
		}
		n.Earliest = min(n.Earliest, right.Earliest)
	}
	return nil
}

func orderSave(tx *badger.Txn, id uint64, before, after catalogOrderNode) error {
	if before.Bit == after.Bit && before.Child == after.Child && before.Value == after.Value && before.At == after.At && before.Earliest == after.Earliest && bytes.Equal(before.Min, after.Min) {
		return nil
	}
	return catalogWrite(tx, catalogID("mc/order/node/", id), after)
}
func orderInsert(tx *badger.Txn, root uint64, key []byte, value uint64, readiness ...int64) (uint64, error) {
	leaf := catalogOrderNode{Min: key, Value: value, Bit: -1}
	if len(readiness) > 0 {
		leaf.At = max(0, readiness[0])
		leaf.Earliest = leaf.At
	}
	if root == 0 {
		return orderAllocate(tx, leaf)
	}
	n, err := orderNode(tx, root)
	if err != nil {
		return 0, err
	}
	before := n
	difference := orderDifference(n.Min, key)
	if n.Bit == -1 && difference == -1 {
		n.Value = value
		n.At, n.Earliest = leaf.At, leaf.Earliest
		return root, orderSave(tx, root, before, n)
	}
	if n.Bit == -1 || difference >= 0 && difference < n.Bit {
		id, err := orderAllocate(tx, leaf)
		if err != nil {
			return 0, err
		}
		parent := catalogOrderNode{Bit: difference}
		branch := orderBit(key, difference)
		parent.Child[branch], parent.Child[1-branch] = id, root
		if err := orderBounds(tx, &parent); err != nil {
			return 0, err
		}
		return orderAllocate(tx, parent)
	}
	branch := orderBit(key, n.Bit)
	n.Child[branch], err = orderInsert(tx, n.Child[branch], key, value, leaf.At)
	if err != nil {
		return 0, err
	}
	if err := orderBounds(tx, &n); err != nil {
		return 0, err
	}
	return root, orderSave(tx, root, before, n)
}
func orderDelete(tx *badger.Txn, root uint64, key []byte) (uint64, error) {
	if root == 0 {
		return 0, nil
	}
	n, err := orderNode(tx, root)
	if err != nil {
		return 0, err
	}
	before := n
	if bytes.Compare(key, n.Min) < 0 {
		return root, nil
	}
	if n.Bit == -1 {
		if !bytes.Equal(key, n.Min) {
			return root, nil
		}
		return 0, tx.Delete(catalogID("mc/order/node/", root))
	}
	if difference := orderDifference(n.Min, key); difference >= 0 && difference < n.Bit {
		return root, nil
	}
	branch := orderBit(key, n.Bit)
	n.Child[branch], err = orderDelete(tx, n.Child[branch], key)
	if err != nil {
		return 0, err
	}
	if n.Child[branch] == 0 {
		return n.Child[1-branch], tx.Delete(catalogID("mc/order/node/", root))
	}
	if err := orderBounds(tx, &n); err != nil {
		return 0, err
	}
	return root, orderSave(tx, root, before, n)
}
func orderLowerBound(tx *badger.Txn, root uint64, key []byte) ([]byte, uint64, error) {
	return orderReadyLowerBound(tx, root, key, math.MaxInt64, nil)
}

// Subtree readiness lets selection skip cooling origins without walking their
// heads, or writing another transaction when their deadlines expire.
func orderReadyLowerBound(tx *badger.Txn, root uint64, key []byte, now int64, delayed func(int64)) ([]byte, uint64, error) {
	if root == 0 {
		return nil, 0, nil
	}
	n, err := orderNode(tx, root)
	if err != nil {
		return nil, 0, err
	}
	comparison := bytes.Compare(n.Min, key)
	if comparison < 0 && n.Bit >= 0 {
		if difference := orderDifference(n.Min, key); difference >= 0 && difference < n.Bit {
			return nil, 0, nil
		}
	}
	if n.Earliest > now {
		if delayed != nil {
			delayed(n.Earliest)
		}
		return nil, 0, nil
	}
	if comparison >= 0 && n.At <= now {
		return n.Min, n.Value, nil
	}
	if n.Bit < 0 {
		return nil, 0, nil
	}
	if comparison < 0 && orderBit(key, n.Bit) == 1 {
		return orderReadyLowerBound(tx, n.Child[1], key, now, delayed)
	}
	result, value, err := orderReadyLowerBound(tx, n.Child[0], key, now, delayed)
	if err != nil || value != 0 {
		return result, value, err
	}
	return orderReadyLowerBound(tx, n.Child[1], key, now, delayed)
}

func orderRoot(tx *badger.Txn, prefix []byte) (uint64, error) {
	var root uint64
	err := catalogRead(tx, append([]byte("mc/order/root/"), prefix...), &root)
	if err == badger.ErrKeyNotFound {
		return 0, nil
	}
	return root, err
}
func orderSet(tx *badger.Txn, prefix, key []byte, value uint64, readiness ...int64) error {
	if !bytes.HasPrefix(key, prefix) || value == 0 {
		return fmt.Errorf("invalid ordered key")
	}
	root, err := orderRoot(tx, prefix)
	if err != nil {
		return err
	}
	previous := root
	root, err = orderInsert(tx, root, key, value, readiness...)
	if err != nil {
		return err
	}
	if root == previous {
		return nil
	}
	return catalogWrite(tx, append([]byte("mc/order/root/"), prefix...), root)
}
func orderRemove(tx *badger.Txn, prefix, key []byte) error {
	root, err := orderRoot(tx, prefix)
	if err != nil {
		return err
	}
	previous := root
	root, err = orderDelete(tx, root, key)
	if err != nil {
		return err
	}
	if root == previous {
		return nil
	}
	rootKey := append([]byte("mc/order/root/"), prefix...)
	if root == 0 {
		return tx.Delete(rootKey)
	}
	return catalogWrite(tx, rootKey, root)
}
