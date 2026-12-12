package frontier

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

// Future revisits can outlive the primary record's detailed metadata. They
// therefore require a separate owner-controlled handoff, not a reconstruction
// from terminal rows whose original request may already have expired.
type RevisitMigrationRecord struct {
	Request      message.FetcherRequest `json:"request"`
	Due          int64                  `json:"due"`
	Origins      []int64                `json:"origins,omitempty"`
	NormalPinned bool                   `json:"normal_pinned,omitempty"`
	Repeated     bool                   `json:"repeated,omitempty"`
}
type RevisitMigrationPage struct {
	Records []RevisitMigrationRecord `json:"records"`
	Cursor  string                   `json:"cursor"`
	Scanned int                      `json:"scanned"`
	Blocked int                      `json:"blocked"`
	Done    bool                     `json:"done"`
}

func (s *MigrationSource) ReadRevisitMigrationPage(ctx context.Context, cursor string, limit int) (page RevisitMigrationPage, err error) {
	if limit < 1 || limit > 128 {
		return page, errors.New("revisit migration page limit must be 1–128")
	}
	if err = ctx.Err(); err != nil {
		return page, err
	}
	prefix := []byte("revisit/")
	start := prefix
	if cursor != "" {
		key, e := hex.DecodeString(cursor)
		if e != nil || !strings.HasPrefix(string(key), string(prefix)) {
			return page, errors.New("invalid revisit migration cursor")
		}
		start = append(key, 0)
	}
	fence := s.store.policy.WriteFence()
	err = s.store.view(func(tx *badger.Txn) error {
		bytesRead := int64(0)
		classifier := newRepeatedClassifier(s.store, tx)
		opts := badger.DefaultIteratorOptions
		opts.Prefix = prefix
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		page.Cursor = cursor
		for it.Seek(start); it.ValidForPrefix(prefix) && page.Scanned < limit; it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			size := it.Item().ValueSize()
			if size > 4<<20 {
				return errors.New("future revisit record exceeds bounded metadata size")
			}
			if page.Scanned > 0 && bytesRead+size > 4<<20 {
				break
			}
			bytesRead += size
			key := it.Item().KeyCopy(nil)
			var due int64
			if _, e := fmt.Sscanf(string(key), "revisit/%d/", &due); e != nil || due < 1 {
				return errors.New("invalid revisit migration deadline")
			}
			var entry revisitEntry
			if e := it.Item().Value(func(raw []byte) error { return json.Unmarshal(raw, &entry) }); e != nil {
				return e
			}
			if string(key) != revisitKey(due, entry.URI) {
				return errors.New("revisit migration identity mismatch")
			}
			for _, ref := range []string{entry.URI, entry.Origin, entry.ScopeRoot} {
				if ref == "" {
					continue
				}
				u, e := url.Parse(ref)
				if e != nil || u.User != nil || u.Hostname() == "" || u.Scheme != "http" && u.Scheme != "https" {
					return errors.New("invalid revisit migration URL")
				}
			}

			page.Scanned++
			page.Cursor = hex.EncodeToString(key)
			if e := s.store.policy.Check(entry.URI); errors.Is(e, protection.ErrBlocked) {
				page.Blocked++
				continue
			} else if e != nil {
				return e
			}
			blocked := func(uri string) bool { return errors.Is(s.store.policy.Check(uri), protection.ErrBlocked) }
			if clearProtectedRequestReferences(&entry.FetcherRequest, blocked) {
				entry.NormalPinned = true
			}
			repeated, e := s.store.candidateRepeated(tx, Candidate{Request: entry.FetcherRequest, Origins: entry.Origins, NormalPinned: entry.NormalPinned}, classifier)
			if e != nil {
				return e
			}
			page.Records = append(page.Records, RevisitMigrationRecord{Request: entry.FetcherRequest, Repeated: repeated, Due: due, Origins: entry.Origins, NormalPinned: entry.NormalPinned})
		}
		page.Done = !it.ValidForPrefix(prefix)
		return nil
	})
	if err == nil {
		err = fence()
	}
	return page, err
}
