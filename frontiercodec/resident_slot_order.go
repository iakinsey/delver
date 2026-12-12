package frontiercodec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
)

// Worker requests use scalar traversal state, not three redundant encoded
// indexes. raw is confined to the standalone primitive's arbitrary-key inputs.
// Durable events keep their existing wire format; recovery builds the same
// resident representation as a live insertion.
type residentSlotOrder struct {
	depth, sequence uint64
	raw             *[4][]byte
	mask            uint8
}

func makeResidentSlotOrder(c ResidentChange) (residentSlotOrder, error) {
	var o residentSlotOrder
	for name, key := range c.Row.Orders {
		k := residentStrategy(name)
		if len(name) != 1 || k < 0 || len(key) == 0 || len(key) > 1024 {
			return o, errors.New("invalid resident ordering")
		}
		o.mask |= 1 << k
	}
	if c.Candidate != nil {
		// validateResidentChange has verified these keys against the candidate.
		o.depth = uint64(c.Candidate.Request.Depth)
		o.sequence = uint64(c.Candidate.Sequence)
		return o, nil
	}
	o.raw = new([4][]byte)
	for name, key := range c.Row.Orders {
		o.raw[residentStrategy(name)] = bytes.Clone(key)
	}
	return o, nil
}

func (o residentSlotOrder) has(k int) bool { return o.mask&(1<<k) != 0 }

func (s *residentSlot) orderKey(k int) []byte {
	if !s.order.has(k) {
		return nil
	}
	if s.order.raw != nil {
		return bytes.Clone(s.order.raw[k])
	}
	o := s.order
	if k == 3 {
		return traversalNumber(o.sequence)
	}
	depth, sequence := o.depth, o.sequence
	if k == 1 {
		depth = uint64(2147483647) - depth
		sequence = uint64(9223372036854775807) - sequence
	}
	prefix := 0
	if k == 2 {
		prefix = len(s.owner.site) + 1
	}
	key := make([]byte, prefix+16)
	if prefix > 0 {
		copy(key, s.owner.site)
	}
	binary.BigEndian.PutUint64(key[prefix:], depth)
	binary.BigEndian.PutUint64(key[prefix+8:], sequence)
	return key
}

func compareResidentSlots(a, b *residentSlot, k int) int {
	if a.order.raw != nil && b.order.raw != nil {
		return bytes.Compare(a.order.raw[k], b.order.raw[k])
	}
	if a.order.raw != nil || b.order.raw != nil {
		return bytes.Compare(a.orderKey(k), b.orderKey(k))
	}
	if k == 2 {
		if n := strings.Compare(a.owner.site, b.owner.site); n != 0 {
			return n
		}
	}
	ad, bd := a.order.depth, b.order.depth
	as, bs := a.order.sequence, b.order.sequence
	if k == 1 {
		ad, bd = uint64(2147483647)-ad, uint64(2147483647)-bd
		as, bs = uint64(9223372036854775807)-as, uint64(9223372036854775807)-bs
	}
	if k != 3 {
		if ad < bd {
			return -1
		}
		if ad > bd {
			return 1
		}
	}
	if as < bs {
		return -1
	}
	if as > bs {
		return 1
	}
	return 0
}
