package frontier

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

// The cache belongs to one bounded read transaction and a pinned policy. It
// caches derived-family validity, never permission to perform a later write.
func detectorMigrationDependencyInvalid(tx *badger.Txn, key string, raw []byte, match func(string) bool, cache map[string]bool) (bool, error) {
	var ids []string
	switch {
	case strings.HasPrefix(key, "repeated/member/"):
		parts := strings.Split(strings.TrimPrefix(key, "repeated/member/"), "/")
		if len(parts) == 2 {
			ids = append(ids, parts[0])
		}
	case strings.HasPrefix(key, "repeated/site/"):
		var state repetition.SiteState
		if err := json.Unmarshal(raw, &state); err != nil {
			return false, err
		}
		ids = append(ids, state.Family)
		for _, observation := range state.Window {
			ids = append(ids, observation.Family)
		}
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		invalid, ok := cache[id]
		if !ok {
			familyKey := "repeated/family/" + id
			item, err := tx.Get([]byte(familyKey))
			if err == badger.ErrKeyNotFound {
				invalid = true
			} else if err != nil {
				return false, err
			} else {
				var family []byte
				err = item.Value(func(value []byte) error { var err error; family, err = replayDecodedCopy(familyKey, value); return err })
				if err != nil {
					return false, err
				}
				if err = ValidateReplayDetectorRecord(familyKey, family); err != nil {
					return false, err
				}
				_, invalid, err = protection.SanitizeJSON(family, match)
				if err != nil {
					return false, err
				}
			}
			if len(cache) < 128 {
				cache[id] = invalid
			}
		}
		if invalid {
			return true, nil
		}
	}
	return false, nil
}

// Invalidation carries only unblocked identities needed to clear derived
// routing/report rows. Rejected evidence and fingerprints never cross the fence.
func detectorMigrationInvalidationReferences(key string, raw []byte, match func(string) bool) ([]string, []string, error) {
	sites, hosts := map[string]bool{}, map[string]bool{}
	addSite := func(name string) {
		if name != "" && !match(site.HTTPURL(name)) {
			sites[site.Key(site.HTTPURL(name))] = true
		}
	}
	addURI := func(raw string) {
		u, err := url.Parse(raw)
		if err == nil && u.Hostname() != "" && !match(site.HTTPURL(u.Hostname())) {
			hosts[strings.ToLower(u.Hostname())] = true
			addSite(u.Hostname())
		}
	}
	switch {
	case strings.HasPrefix(key, "repeated/family/"):
		var f repetition.FamilyState
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, nil, err
		}
		addSite(f.Prototype.Site)
		addURI(f.Prototype.URI)
		addURI(f.Prototype.RequestedURI)
		for _, e := range f.Evidence {
			addSite(e.Site)
			addURI(e.URI)
		}
	case strings.HasPrefix(key, "repeated/site/"):
		var s repetition.SiteState
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, nil, err
		}
		addSite(s.Site)
		addURI(s.URI)
		for _, o := range s.Window {
			addURI(o.URI)
		}
	case strings.HasPrefix(key, "repeated/member/"):
		parts := strings.Split(strings.TrimPrefix(key, "repeated/member/"), "/")
		if len(parts) == 2 {
			addSite(parts[1])
		}
	}
	var a, b []string
	for s := range sites {
		if s != "" {
			a = append(a, s)
		}
	}
	for h := range hosts {
		b = append(b, h)
	}
	sort.Strings(a)
	sort.Strings(b)
	return a, b, nil
}
