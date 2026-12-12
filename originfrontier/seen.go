package originfrontier

// This exact fingerprint map is for the initial RAM diagnostic only. It is not
// the final bounded cold-history representation. Hash collisions are acceptable
// discovery loss in this experiment, never a protection or destination decision.
import (
	"crypto/sha256"
	"encoding/binary"
)

func URLFingerprint(url string) uint64 {
	sum := sha256.Sum256([]byte(url))
	return binary.LittleEndian.Uint64(sum[:8])
}
func (c *Core) Remember(site, url string) {
	if site == "" || url == "" {
		return
	}
	if c.history != nil {
		c.history.Insert(URLFingerprint(url))
		c.known = int(c.history.RetainedInsertions())
		return
	}
	if c.seen[site] == nil {
		c.seen[site] = map[uint64]struct{}{}
	}
	hash := URLFingerprint(url)
	if _, ok := c.seen[site][hash]; !ok {
		c.seen[site][hash] = struct{}{}
		c.known++
	}
}
func (c *Core) wasSeen(site, url string) bool {
	if c.history != nil {
		return c.history.Contains(URLFingerprint(url))
	}
	_, ok := c.seen[site][URLFingerprint(url)]
	return ok
}
func (c *Core) autoWork(w Work, force bool) (Work, bool) {
	if id, ok := c.urls[w.URL]; ok {
		w.ID = id
		return w, true
	}
	if !force && ((c.history != nil && c.history.Suppresses(w)) || (c.history == nil && c.wasSeen(w.Site, w.URL))) {
		return w, false
	}
	w.ID = URLFingerprint(w.URL) & (^uint64(0) >> 1)
	if w.ID == 0 {
		w.ID = 1
	}
	for {
		if entry := c.entries[w.ID]; entry == nil || entry.work.URL == w.URL {
			break
		}
		w.ID++
		if w.ID>>63 != 0 {
			w.ID = 1
		}
	}
	return w, true
}
