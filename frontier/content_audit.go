package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"strings"
)

// InspectMetadata validates the current logical snapshot. Retired versions can
// reference already-collected value logs; offline cleanup rebuilds copies that
// retain old indexed versions before certifying physical output removal.
// Unfamiliar namespaces and value encodings remain errors.
func InspectMetadata(ctx context.Context, db *badger.DB, inspect func([]byte) error) error {
	return InspectMetadataRecords(ctx, db, func(_ string, _, decoded []byte, _ uint64) error {
		if decoded == nil {
			return nil
		}
		return inspect(decoded)
	})
}

// InspectMetadataRecords visits only current, validated metadata. The callback's
// byte slices are valid only during the call; historical versions are excluded.
// Callers must own the database normally, including its lock.
func InspectMetadataRecords(ctx context.Context, db *badger.DB, inspect func(string, []byte, []byte, uint64) error) error {
	supported := map[string]bool{}
	for _, namespace := range []string{"b", "budget", "cool", "d", "discovery", "e", "failures", "fh", "fhs", "h", "hash", "hs", "meta", "migration", "origin", "p", "repeated", "reserved", "retry", "retry_ready", "revisit", "reward", "site_pending", "site_reward", "staged", "trap", "u"} {
		supported[namespace] = true
	}
	// Scheduling namespaces are defined by the scheduler, including fresh and
	// repeated classes. Keep the auditor aligned without admitting arbitrary keys.
	for _, repeated := range []bool{false, true} {
		for _, attempt := range []int{0, 1} {
			candidate := Candidate{Repeated: repeated}
			candidate.Request.Attempt = attempt
			for _, key := range schedulingKeys(candidate) {
				supported[strings.SplitN(key, "/", 2)[0]] = true
			}
		}
	}
	return db.View(func(tx *badger.Txn) error {
		catalog, err := readOriginCatalogMigration(tx)
		if err != nil {
			return err
		}
		options := badger.DefaultIteratorOptions
		options.AllVersions = false
		options.PrefetchValues = false
		it := tx.NewIterator(options)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			if item.IsDeletedOrExpired() {
				continue
			}
			if item.UserMeta() != 0 {
				return fmt.Errorf("unsupported frontier metadata attributes")
			}
			key := string(item.Key())
			namespace := strings.SplitN(key, "/", 2)[0]
			if !supported[namespace] && !(namespace == "mc" && catalog.Version == originCatalogFormat) {
				return fmt.Errorf("unsupported frontier namespace %q in copy", namespace)
			}
			if e := item.Value(func(value []byte) error {
				if namespace == "mc" {
					decoded, err := inspectCatalogValue(key, value)
					if err != nil {
						return err
					}
					return inspect(key, value, decoded, item.ExpiresAt())
				}
				if len(value) == 0 {
					return inspect(key, value, nil, item.ExpiresAt())
				}
				if namespace == "hash" {
					return fmt.Errorf("unexpected response-hash marker payload")
				}
				if key == "meta/fresh_index_v1" && len(value) == 1 && value[0] == 1 {
					return inspect(key, value, nil, item.ExpiresAt())
				}
				raw, e := decodeStored(key, value)
				if e != nil {
					return e
				}
				if !json.Valid(raw) {
					return fmt.Errorf("unsupported frontier metadata encoding")
				}
				return inspect(key, value, raw, item.ExpiresAt())
			}); e != nil {
				return e
			}
		}
		return nil
	})
}
