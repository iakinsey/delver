package frontier

import (
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
)

// Only immutable lookup decisions are shared, never page bodies, profiles or
// observation windows. The cache belongs to one committed read transaction and
// disappears with it; a different revision cannot reuse its classifications.
type repeatedReadCache struct {
	epoch          string
	settings       repetition.Settings
	sources        map[int64]bool
	families       map[string]bool
	references     map[string]int64
	referenceBytes int
}

// Call inside boundedReadView, which owns the snapshot's one-reader gate.
// Ordinary legacy transactions retain their existing delivery-local caches.
func (s *Store) repeatedReadClassifier(tx *badger.Txn) *repeatedClassifier {
	c := newRepeatedClassifier(s, tx)
	s.originViews.mu.Lock()
	defer s.originViews.mu.Unlock()
	view := s.originViews.current
	if view == nil || view.tx != tx {
		return c
	}
	settings := s.repeatedSettings()
	if view.repeated == nil || view.repeated.epoch != s.repeatedEpoch || view.repeated.settings != settings {
		view.repeated = &repeatedReadCache{epoch: s.repeatedEpoch, settings: settings, sources: map[int64]bool{}, families: map[string]bool{}, references: map[string]int64{}}
	}
	c.shared = view.repeated
	return c
}

func (c *repeatedClassifier) rememberSource(id int64, value bool) {
	c.sources[id] = value
	if c.shared != nil && len(c.shared.sources) < 4096 {
		c.shared.sources[id] = value
	}
}
func (c *repeatedClassifier) rememberReference(uri string, id int64) {
	c.references[uri] = id
	if c.shared != nil && len(c.shared.references) < 256 && len(uri) <= (64<<10)-c.shared.referenceBytes {
		if _, exists := c.shared.references[uri]; !exists {
			c.shared.referenceBytes += len(uri)
		}
		c.shared.references[uri] = id
	}
}
func (c *repeatedClassifier) rememberFamily(id string, value bool) {
	c.families[id] = value
	if c.shared != nil && len(c.shared.families) < 256 && len(id) <= 128 {
		c.shared.families[id] = value
	}
}
