package frontier

// One-time input to a replacement scheduler. No legacy reducer, ordering index,
// publication receipt or family state is required by the replacement hot path.
import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/types/message"
	"io"
	"strconv"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

type MigrationPrimaryPage struct {
	Records []Candidate
	Cursor  string
	Scanned int
	Done    bool
	Blocked int
}

// MigrationPrimary reads authoritative records in bounded seek pages. Its
// caller owns the source database; a live directory must never be copied or
// opened by a second process. The cursor is advanced only after destination
// commits. Deleted cursors resume at the next key.
func (s *Store) MigrationPrimary(ctx context.Context, after string, limit int) (page MigrationPrimaryPage, err error) {
	page.Cursor = after
	if e := ctx.Err(); e != nil {
		return page, e
	}
	if s.closed.Load() {
		return page, fmt.Errorf("legacy frontier source is closed")
	}
	if limit < 1 || limit > 128 {
		return page, fmt.Errorf("migration page must contain 1–128 records")
	}
	err = s.view(func(tx *badger.Txn) error {
		prefix, e := primaryPrefix(tx)
		if e != nil {
			return e
		}
		if after != "" && (prefix == "mc/url/") != strings.HasPrefix(after, "id:") {
			return fmt.Errorf("migration primary namespace changed")
		}
		seek, e := primarySeek(prefix, after)
		if e != nil {
			return e
		}
		if seek != "" && !strings.HasPrefix(seek, prefix) {
			return fmt.Errorf("migration cursor belongs to another namespace")
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte(prefix)
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		if seek == "" {
			it.Seek(opts.Prefix)
		} else {
			it.Seek([]byte(seek))
			if it.ValidForPrefix(opts.Prefix) && string(it.Item().Key()) == seek {
				it.Next()
			}
		}
		for it.ValidForPrefix(opts.Prefix) && page.Scanned < limit {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := string(it.Item().Key())
			var candidate Candidate
			if e = read(tx, key, &candidate); e != nil {
				return e
			}
			page.Scanned++
			page.Cursor = primaryCursor(prefix, key)
			if candidate.Request.URI == "" || candidate.Sequence <= 0 {
				return fmt.Errorf("invalid authoritative migration record")
			}
			if e = s.policy.Check(candidate.Request.URI); errors.Is(e, protection.ErrBlocked) {
				page.Blocked++
			} else if e != nil {
				return e
			} else {
				for _, ref := range []*string{&candidate.Request.Origin, &candidate.Request.ScopeRoot} {
					if *ref == "" {
						continue
					}
					if e = s.policy.Check(*ref); errors.Is(e, protection.ErrBlocked) {
						*ref = ""
					} else if e != nil {
						return e
					}
				}
				page.Records = append(page.Records, candidate)
			}
			it.Next()
		}
		page.Done = !it.ValidForPrefix(opts.Prefix)
		return nil
	})
	return page, err
}

// MigrationStaged reads existing durable discoveries without invoking admission
// or the legacy classifier. Parked discoveries remain explicitly parked inputs;
// the destination must not schedule them as ordinary discoveries.
type MigrationStagedPage struct {
	Requests         []message.FetcherRequest
	Cursor           string
	Scanned, Blocked int
	Done             bool
	Parked           bool
}

func (s *Store) MigrationStaged(ctx context.Context, after string, limit int, parked bool) (page MigrationStagedPage, err error) {
	page.Cursor = after
	page.Parked = parked
	if limit < 1 || limit > 128 {
		return page, fmt.Errorf("migration page must contain 1–128 records")
	}
	if e := ctx.Err(); e != nil {
		return page, e
	}
	if s.closed.Load() {
		return page, fmt.Errorf("legacy frontier source is closed")
	}
	prefix := "staged/"
	if parked {
		prefix = "trap/staged/"
	}
	if after != "" && !strings.HasPrefix(after, prefix) {
		return page, fmt.Errorf("migration cursor belongs to another namespace")
	}
	err = s.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.Prefix = []byte(prefix)
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		if after == "" {
			it.Seek(opts.Prefix)
		} else {
			it.Seek([]byte(after))
			if it.ValidForPrefix(opts.Prefix) && string(it.Item().Key()) == after {
				it.Next()
			}
		}
		for it.ValidForPrefix(opts.Prefix) && page.Scanned < limit {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := string(it.Item().Key())
			discoveryKey := key
			if parked {
				discoveryKey, err = parkedDiscoveryKey(key)
				if err != nil {
					return err
				}
			}
			parts := strings.Split(discoveryKey, "/")
			if len(parts) != 3 || len(parts[1]) != 64 {
				return fmt.Errorf("unsupported staged migration key")
			}
			if _, e := hex.DecodeString(parts[1]); e != nil {
				return e
			}
			ordinal, e := strconv.ParseUint(parts[2], 10, 64)
			if e != nil || fmt.Sprintf("%08d", ordinal) != parts[2] {
				return fmt.Errorf("invalid staged migration position")
			}
			var remaining int
			receipt := fmt.Sprintf("discovery/%s/%08d", parts[1], ordinal-ordinal%128)
			if e = read(tx, receipt, &remaining); e != nil {
				return fmt.Errorf("staged migration receipt missing: %w", e)
			}
			if remaining < 1 || remaining > 128 {
				return fmt.Errorf("invalid staged migration receipt")
			}
			var request message.FetcherRequest
			if e = it.Item().Value(func(raw []byte) error {
				decoder := json.NewDecoder(bytes.NewReader(raw))
				decoder.DisallowUnknownFields()
				if e := decoder.Decode(&request); e != nil {
					return e
				}
				var extra interface{}
				if e := decoder.Decode(&extra); e != io.EOF {
					return fmt.Errorf("unexpected staged migration data")
				}
				return nil
			}); e != nil {
				return e
			}
			page.Scanned++
			page.Cursor = key
			if _, e = Normalize(request.URI, ""); e != nil {
				return e
			}
			if e = s.policy.Check(request.URI); errors.Is(e, protection.ErrBlocked) {
				page.Blocked++
			} else if e != nil {
				return e
			} else {
				for _, ref := range []*string{&request.Origin, &request.ScopeRoot} {
					if *ref == "" {
						continue
					}
					if e = s.policy.Check(*ref); errors.Is(e, protection.ErrBlocked) {
						*ref = ""
					} else if e != nil {
						return e
					}
				}
				page.Requests = append(page.Requests, request)
			}
			it.Next()
		}
		page.Done = !it.ValidForPrefix(opts.Prefix)
		return nil
	})
	return page, err
}
