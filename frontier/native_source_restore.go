package frontier

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/site"
)

// RestoreNativeSourceReferences provides ordinary legacy classifier references
// for sources observed after native activation. Native scheduling uses exact
// host routing rather than allocating a numeric legacy source on every page.
// This administrative translation creates only routing references; it must not
// add an observation, invent a fetch timestamp, or change detector windows.
// Project the authoritative site/family evidence before calling this method.
func (s *MigrationSource) RestoreNativeSourceReferences(ctx context.Context, sources []string) (map[string]int64, error) {
	if len(sources) > 128 || s.store.policy == nil {
		return nil, errors.New("bounded source restoration and current protection required")
	}
	refs := make([]string, 0, len(sources))
	seen := map[string]bool{}
	for _, raw := range sources {
		if raw == "" || seen[raw] {
			continue
		}
		uri, err := Normalize(raw, "")
		if err != nil || uri != raw {
			return nil, errors.New("canonical restored source required")
		}
		seen[raw] = true
		refs = append(refs, raw)
	}
	store := s.store
	fence := store.policy.WriteFence()
	out := map[string]int64{}
	err := store.policy.GuardMany(refs, func() error {
		store.mu.Lock()
		defer store.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fence(); err != nil {
			return err
		}
		if err := store.checkDisk(); err != nil {
			return err
		}
		return store.update(func(tx *badger.Txn) error {
			for _, uri := range refs {
				if err := ctx.Err(); err != nil {
					return err
				}
				key := "repeated/page/" + repeatedPageKey(uri)
				var page repeatedPage
				if err := optionalEvidenceRead(store.detectorTransaction(tx), key, &page); err != nil {
					return err
				}
				if page.ID == 0 {
					var next int64
					if err := read(tx, "repeated/source_sequence", &next); err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
						return err
					}
					if next < 0 || next == math.MaxInt64 {
						return errors.New("legacy source identity exhausted")
					}
					page = repeatedPage{ID: next + 1, URI: uri, Site: site.Key(uri), Reason: "unavailable"}
					if err := write(tx, "repeated/source_sequence", page.ID); err != nil {
						return err
					}
				} else if page.URI != uri || page.Site != site.Key(uri) {
					return errors.New("legacy source identity mismatch")
				}
				var host repeatedSite
				if err := optionalEvidenceRead(store.detectorTransaction(tx), "repeated/site/"+page.Site, &host); err != nil {
					return err
				}
				// Match native exact-host routing using the retained observations,
				// not the site's aggregate label or a guessed page membership.
				routing := repeatedHostMembership(host.Window, uri, page.Site, host.Epoch, store.repeatedSettings())
				page.Epoch, page.Family = routing.Epoch, routing.Family
				if err := write(tx, key, page); err != nil {
					return err
				}
				if err := write(tx, fmt.Sprintf("repeated/source/%020d", page.ID), page); err != nil {
					return err
				}
				out[uri] = page.ID
			}
			return fence()
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
