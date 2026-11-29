package frontier

import (
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"time"
)

// A forwarded delivery is not content evidence for its requesting host. Retain
// its delivery identity for replay and clear stale routing of the source URL,
// without borrowing the target's family or changing either site's observations.
func (s *Store) recordRepeatedForward(tx *badger.Txn, p repetition.Profile, live bool, epoch int64) error {
	if p.RequestedURI == "" || p.RequestedURI == p.URI {
		return nil
	}
	key := "repeated/page/" + repeatedPageKey(p.RequestedURI)
	var old repeatedPage
	if err := repeatedRead(tx, key, &old); err != nil {
		return err
	}
	if old.Epoch == s.repeatedEpoch {
		if !live && epoch > 0 && old.LastLive >= epoch {
			return nil
		}
		if old.Event == p.Event || old.Timestamp > p.Timestamp || old.Timestamp == p.Timestamp && old.QueuedAt > p.QueuedAt {
			return nil
		}
	}
	if old.ID == 0 {
		if err := increment(tx, "repeated/source_sequence", 1); err != nil {
			return err
		}
		if err := read(tx, "repeated/source_sequence", &old.ID); err != nil {
			return err
		}
	}
	next := repeatedPage{ID: old.ID, URI: p.RequestedURI, Site: site.Key(p.RequestedURI), Event: p.Event, Timestamp: p.Timestamp, QueuedAt: p.QueuedAt, Epoch: s.repeatedEpoch, Reason: "forwarded"}
	// Scheme/path redirects on the same exact host retain ownership. A
	// different hostname (including a sibling subdomain) cannot borrow it.
	if repeatedHostname(p.RequestedURI) == repeatedHostname(p.URI) {
		var target repeatedPage
		if err := repeatedRead(tx, "repeated/page/"+repeatedPageKey(p.URI), &target); err != nil {
			return err
		}
		if target.Epoch == s.repeatedEpoch && target.Event == p.Event {
			next.Family = target.Family
		}
	}
	if live {
		next.LastLive = time.Now().UnixNano()
	}
	if err := write(tx, key, next); err != nil {
		return err
	}
	if err := write(tx, fmt.Sprintf("repeated/source/%020d", next.ID), next); err != nil {
		return err
	}
	if err := increment(tx, "repeated/coverage/forwarded", 1); err != nil {
		return err
	}
	if old.Family != next.Family {
		return s.markRepeatedRouting(tx)
	}
	return nil
}
