package originfrontier

import (
	"context"
	"errors"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"sort"
)

type spineTrapHead struct {
	Family trap.Family
	Digest string
	Bytes  int64
}

// Accessed only by this physical shard's existing command owner. This is
// derived resident state, not another owner, writer or global family catalog.
type spineTrapResident struct {
	heads         map[string]spineTrapHead
	clock         []string
	next          int
	bytes, budget int64
	limit         int
}

func newSpineTrapResident(budget int64, limit int) *spineTrapResident {
	return &spineTrapResident{heads: map[string]spineTrapHead{}, budget: budget, limit: limit}
}
func trapResidentBytes(f trap.Family) int64 {
	n := int64(2048 + len(f.ID) + cap(f.Signature)*8 + cap(f.URLs)*8 + cap(f.Patterns)*8 + cap(f.Destinations)*32 + cap(f.Observations)*128 + len(f.SitePatterns)*128)
	for _, v := range f.Destinations {
		n += int64(len(v))
	}
	for _, o := range f.Observations {
		n += int64(len(o.URI) + len(o.Site))
	}
	for site, values := range f.SitePatterns {
		n += int64(len(site) + cap(values)*8)
	}
	return n
}
func (c *spineTrapResident) drop(id string) {
	if old, ok := c.heads[id]; ok {
		c.bytes -= old.Bytes
		delete(c.heads, id)
	}
}
func (c *spineTrapResident) put(f trap.Family, digest string) {
	size := trapResidentBytes(f)
	c.drop(f.ID)
	if size > c.budget || c.limit < 1 {
		return
	}
	// The clock bounds retained keys as well as family data. Replacements reuse
	// their existing slot; evicted keys can never grow a second unbounded list.
	slot := -1
	for i, key := range c.clock {
		if key == f.ID {
			slot = i
			break
		}
	}
	for c.bytes+size > c.budget || len(c.heads) >= c.limit {
		if len(c.clock) == 0 {
			return
		}
		key := c.clock[c.next]
		c.next = (c.next + 1) % len(c.clock)
		c.drop(key)
	}
	if slot < 0 {
		if len(c.clock) < c.limit {
			c.clock = append(c.clock, f.ID)
		} else {
			c.drop(c.clock[c.next])
			c.clock[c.next] = f.ID
			c.next = (c.next + 1) % len(c.clock)
		}
	}
	c.heads[f.ID] = spineTrapHead{Family: f, Digest: digest, Bytes: size}
	c.bytes += size
}

func trapHeadMatches(f trap.Family, match func(string) bool) bool {
	for _, o := range f.Observations {
		if match(o.URI) || match(site.HTTPURL(o.Site)) {
			return true
		}
	}
	for _, destination := range f.Destinations {
		if match(site.HTTPURL(destination)) {
			return true
		}
	}
	for canonical := range f.SitePatterns {
		if match(site.HTTPURL(canonical)) {
			return true
		}
	}
	return false
}

// Purge participates in the owning command loop. No cache map is read from a
// concurrent cleanup goroutine, and completion verifies it as well as storage.
func (s *SpineStore) cleanTrapResident(ctx context.Context, match func(string) bool, remove bool) error {
	if s.trapResident == nil {
		return nil
	}
	after := ""
	for {
		var next string
		done := false
		err := s.submit(ctx, spineRequest{administrative: true, apply: func(_ *spineView, _ *pebble.Batch) error {
			keys := make([]string, 0, len(s.trapResident.heads))
			for key := range s.trapResident.heads {
				if key > after {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			done = len(keys) <= 128
			if len(keys) > 128 {
				keys = keys[:128]
			}
			for _, key := range keys {
				if err := ctx.Err(); err != nil {
					return err
				}
				if trapHeadMatches(s.trapResident.heads[key].Family, match) {
					if !remove {
						return errors.New("matching resident trap evidence remains")
					}
					s.trapResident.drop(key)
				}
				next = key
			}
			return errSpineAlreadyCommitted
		}}).err
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		after = next
	}
}
