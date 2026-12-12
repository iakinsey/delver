package frontier

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/dgraph-io/badger/v3"
)

// RefreshNativeSourceRouting rebases the retained legacy source IDs onto the
// exported exact-host windows, including parents referenced only by the old
// staged backlog. It changes no observations or source identities.
func (s *MigrationSource) RefreshNativeSourceRouting(ctx context.Context, after string, limit int) (next string, scanned int, done bool, err error) {
	if limit < 1 || limit > 128 {
		return after, 0, false, errors.New("source routing refresh requires 1–128 records")
	}
	prefix := []byte("repeated/page/")
	start := prefix
	if after != "" {
		key, e := hex.DecodeString(after)
		if e != nil || !strings.HasPrefix(string(key), string(prefix)) {
			return after, 0, false, errors.New("invalid source routing refresh cursor")
		}
		start = append(key, 0)
	}
	var uris []string
	next = after
	err = s.store.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = prefix
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek(start); it.ValidForPrefix(prefix) && len(uris) < limit; it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := it.Item().KeyCopy(nil)
			var page repeatedPage
			if e := read(tx, string(key), &page); e != nil {
				return e
			}
			if page.ID < 1 || page.URI == "" || string(key) != "repeated/page/"+repeatedPageKey(page.URI) {
				return errors.New("invalid retained source routing identity")
			}
			uris = append(uris, page.URI)
			next = hex.EncodeToString(key)
		}
		done = !it.ValidForPrefix(prefix)
		return nil
	})
	if err != nil {
		return after, 0, false, err
	}
	if _, err = s.RestoreNativeSourceReferences(ctx, uris); err != nil {
		return after, 0, false, err
	}
	return next, len(uris), done, nil
}
