package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
)

// Defer advances a durable inspection cursor, not the origin FIFO, URL order,
// sequence or a discovery acknowledgment. Full-capacity new URLs cannot hide
// coalescible/better-path variants further along the same origin's mailbox.
func (m *ResidentMailbox) Defer(ctx context.Context, hint ResidentMailboxHint) error {
	m.writer.Lock()
	defer m.writer.Unlock()
	if err := validateResidentOwner(m.engine); err != nil {
		return err
	}
	var origin residentMailOrigin
	err := m.policy.GuardOrigin(hint.Origin+"/", func() error {
		return m.lab.WithURLMutation(m.owner, func(engine Engine) error {
			var node residentMailNode
			raw, err := engine.Get(ctx, residentMailNodeKey(hint.ID))
			if err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &node); err != nil {
				return err
			}
			if node.ID != hint.ID || node.Origin != hint.Origin || node.Site != hint.Site {
				return errors.New("deferred cursor differs from mailbox identity")
			}
			raw, err = engine.Get(ctx, residentMailOriginKey(node.Origin))
			if err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &origin); err != nil {
				return err
			}
			current := origin.Seek
			if current == 0 {
				current = origin.Head
			}
			if current != hint.ID {
				return ErrReadChanged
			}
			origin.Seek = node.Next
			if origin.Seek == 0 {
				origin.Seek = origin.Head
			}
			origin.Version++
			if origin.Version == 0 {
				return errors.New("mailbox cursor version exhausted")
			}
			encoded, _ := json.Marshal(origin)
			// Only an existing, allowed origin record is updated while its physical
			// writer is held. URL-scoped blocks may be skipped without copying their
			// URL or recreating a node removed by cleanup.
			return engine.Commit(ctx, []Mutation{{Record: Record{residentMailOriginKey(node.Origin), encoded}}})
		})
	})
	if err != nil {
		return err
	}

	m.remember(origin)
	return nil
}

// Unlink only the consumed node. The original FIFO and all remaining positions
// remain intact when an inspection cursor consumes a node beyond its head.
func (m *ResidentMailbox) removeConsumedNode(ctx context.Context, origin *residentMailOrigin, node residentMailNode) ([]Mutation, error) {
	changes := []Mutation{{Record: Record{Key: residentMailNodeKey(node.ID)}, Delete: true}}
	if origin.Count == 0 {
		return nil, errors.New("mailbox node counter underflow")
	}
	if node.Previous == 0 {
		if origin.Head != node.ID {
			return nil, errors.New("mailbox head linkage differs")
		}
		origin.Head = node.Next
	} else {
		raw, err := m.engine.Get(ctx, residentMailNodeKey(node.Previous))
		if err != nil {
			return nil, err
		}
		var previous residentMailNode
		if err = json.Unmarshal(raw, &previous); err != nil {
			return nil, err
		}
		if previous.Next != node.ID || previous.Origin != node.Origin {
			return nil, errors.New("mailbox predecessor linkage differs")
		}
		previous.Next = node.Next
		encoded, _ := json.Marshal(previous)
		changes = append(changes, Mutation{Record: Record{residentMailNodeKey(previous.ID), encoded}})
	}
	if node.Next == 0 {
		if origin.Tail != node.ID {
			return nil, errors.New("mailbox tail linkage differs")
		}
		origin.Tail = node.Previous
	} else {
		raw, err := m.engine.Get(ctx, residentMailNodeKey(node.Next))
		if err != nil {
			return nil, err
		}
		var next residentMailNode
		if err = json.Unmarshal(raw, &next); err != nil {
			return nil, err
		}
		if next.Previous != node.ID || next.Origin != node.Origin {
			return nil, errors.New("mailbox successor linkage differs")
		}
		next.Previous = node.Previous
		encoded, _ := json.Marshal(next)
		changes = append(changes, Mutation{Record: Record{residentMailNodeKey(next.ID), encoded}})
	}
	origin.Count--
	if origin.Seek == node.ID || origin.Seek == 0 {
		origin.Seek = node.Next
		if origin.Seek == 0 {
			origin.Seek = origin.Head
		}
	}
	if origin.Count == 0 {
		if origin.Head != 0 || origin.Tail != 0 {
			return nil, errors.New("empty mailbox retains linked nodes")
		}
		origin.Seek = 0
	} else if origin.Head == 0 || origin.Tail == 0 {
		return nil, errors.New("nonempty mailbox lost linked nodes")
	}
	return changes, nil
}
