package frontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"io"
	"net/url"
	"strings"

	"github.com/dgraph-io/badger/v3"
)

type ReplayPrimaryCensus struct {
	Complete            bool             `json:"complete"`
	Records             int64            `json:"records"`
	Active              int64            `json:"active"`
	States              map[string]int64 `json:"states"`
	ExpectedIndexes     map[string]int64 `json:"expected_indexes"`
	ActualIndexes       map[string]int64 `json:"actual_indexes"`
	WrongReferences     int64            `json:"wrong_references"`
	MissingIndexes      int64            `json:"missing_indexes"`
	MissingPending      int64            `json:"missing_pending"`
	StaleIndexes        map[string]int64 `json:"stale_indexes"`
	LogicalSHA256       string           `json:"logical_sha256"`
	Emitted             int64            `json:"emitted,omitempty"`
	OmittedBlocked      int64            `json:"omitted_blocked,omitempty"`
	ProjectedReferences int64            `json:"projected_references,omitempty"`
}

type ReplayPrimaryRecord struct {
	ID           uint64            `json:"id,omitempty"`
	Site         string            `json:"site,omitempty"`
	HTTPOrigin   string            `json:"http_origin,omitempty"`
	Ordering     map[string][]byte `json:"ordering,omitempty"`
	Candidate    Candidate         `json:"candidate"`
	TrapExcluded bool              `json:"trap_excluded"`
}

// ReplayPrimaryCandidates streams authoritative URL records, not the derived
// pending index. This prevents an old index defect from silently omitting work
// from the comparison or migration. Output contains request metadata only.
func (s *Store) ReplayPrimaryCandidates(ctx context.Context, out io.Writer, progress func(int64), blocked ...func(string) bool) (result ReplayPrimaryCensus, err error) {
	return s.replayPrimaryCandidates(ctx, out, progress, false, blocked...)
}

// ReplayProtectedPrimaryCohort exports only a critical-operation fixture. It
// does not export a database, counters, receipts, or a resumable crawl. The
// source census/hash still covers every authoritative primary record. Only
// this derived cohort omits blocked destinations and clears blocked provenance
// using the same candidate policy as ordinary cleanup.
func (s *Store) ReplayProtectedPrimaryCohort(ctx context.Context, out io.Writer, progress func(int64), match func(string) bool) (ReplayPrimaryCensus, error) {
	if match == nil {
		return ReplayPrimaryCensus{}, fmt.Errorf("protection predicate required")
	}
	return s.replayPrimaryCandidates(ctx, out, progress, true, match)
}

func (s *Store) replayPrimaryCandidates(ctx context.Context, out io.Writer, progress func(int64), project bool, blocked ...func(string) bool) (result ReplayPrimaryCensus, err error) {
	result.States = map[string]int64{}
	result.ExpectedIndexes = map[string]int64{}
	result.ActualIndexes = map[string]int64{}
	result.StaleIndexes = map[string]int64{}
	enc := json.NewEncoder(out)
	digest := sha256.New()
	trapSites := map[string]bool{}
	trapKnown := map[string]bool{}
	err = s.view(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		prefix, e := primaryPrefix(tx)
		if e != nil {
			return e
		}
		opts.Prefix = []byte(prefix)
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			key := string(it.Item().Key())
			var c Candidate
			if e := read(tx, key, &c); e != nil {
				return e
			}
			uriBlocked := false
			if e := s.policy.Check(c.Request.URI); e != nil {
				if !project || !errors.Is(e, protection.ErrBlocked) {
					return fmt.Errorf("primary census requires sanitized records: %w", e)
				}
				uriBlocked = true
			}
			for _, check := range blocked {
				if check != nil && check(c.Request.URI) {
					if !project {
						return fmt.Errorf("primary census requires sanitized records")
					}
					uriBlocked = true
				}
			}
			if (prefix == "u/" && key != "u/"+c.Request.URI) || c.Sequence <= 0 {
				return fmt.Errorf("invalid authoritative URL identity")
			}
			id := uint64(c.Sequence)
			if len(result.States) >= 32 && result.States[c.State] == 0 {
				return fmt.Errorf("unsupported URL state cardinality")
			}
			result.States[c.State]++
			result.Records++
			if c.Terminal == 0 && c.State != "trap_parked" {
				result.Active++
				if c.State == "pending" || c.State == "reserved" {
					if _, e := tx.Get([]byte(index(c))); e == badger.ErrKeyNotFound {
						result.MissingPending++
					} else if e != nil {
						return e
					} else {
						var uri string
						if e := read(tx, index(c), &uri); e != nil {
							return e
						}
						if uri != c.Request.URI {
							result.WrongReferences++
						}
					}
				}
			}
			if prefix == "mc/url/" {
				model := originCatalogModel{}
				var e error
				id, e = model.exactID(tx, c.Request.URI)
				if e != nil {
					return e
				}
				if !bytes.Equal(catalogID("mc/url/", id), []byte(key)) {
					result.WrongReferences++
				}
				if catalogPending(c) {
					parsed, e := url.Parse(c.Request.URI)
					if e != nil {
						return e
					}
					var origin catalogOrigin
					if e := catalogRead(tx, []byte("mc/origin/"+parsed.Scheme+"://"+parsed.Host), &origin); e != nil {
						return e
					}
					for _, strategy := range catalogStrategies(catalogClass(c)) {
						k := append(catalogQueuePrefix(origin.ID, catalogClass(c), strategy), catalogOrdering(strategy, c)...)
						result.ExpectedIndexes["mc/q"]++
						item, e := tx.Get(k)
						if e == badger.ErrKeyNotFound {
							result.MissingIndexes++
							continue
						}
						if e != nil {
							return e
						}
						raw, e := item.ValueCopy(nil)
						if e != nil {
							return e
						}
						if !bytes.Equal(raw, catalogNumber(id)) {
							result.WrongReferences++
						}
					}
				}
			} else if c.Terminal == 0 && (c.State == "pending" || c.State == "reserved") {
				for _, key := range schedulingKeys(c) {
					prefix, _, _ := strings.Cut(key, "/")
					result.ExpectedIndexes[prefix]++
					if _, e := tx.Get([]byte(key)); e == badger.ErrKeyNotFound {
						result.MissingIndexes++
					} else if e != nil {
						return e
					} else {
						var uri string
						if e := read(tx, key, &uri); e != nil {
							return e
						}
						if uri != c.Request.URI {
							result.WrongReferences++
						}
					}
				}
			}
			if e := it.Item().Value(func(raw []byte) error { digestPart(digest, []byte(key)); digestPart(digest, raw); return nil }); e != nil {
				return e
			}
			if uriBlocked {
				result.OmittedBlocked++
				continue
			}
			if project {
				for _, check := range blocked {
					if check != nil && clearProtectedRequestReferences(&c.Request, check) {
						c.NormalPinned = true
						c.Repeated = false
						result.ProjectedReferences++
					}
				}
			}
			excluded := false
			if c.Terminal == 0 {
				key := site.Key(c.Request.URI)
				if trapKnown[key] {
					excluded = trapSites[key]
				} else {
					excluded = s.trapBlocked(tx, c.Request.URI)
					if len(trapKnown) < 65536 {
						trapKnown[key] = true
						trapSites[key] = excluded
					}
				}
			}
			u, e := url.Parse(c.Request.URI)
			if e != nil {
				return e
			}
			ordering := map[string][]byte{}
			for _, strategy := range catalogStrategies(catalogClass(c)) {
				key := catalogOrdering(strategy, c)
				if strategy == 'h' {
					key = append(append([]byte(site.Key(c.Request.URI)), 0), key...)
				}
				ordering[string(strategy)] = key
			}
			if e := enc.Encode(ReplayPrimaryRecord{ID: id, Site: site.Key(c.Request.URI), HTTPOrigin: u.Scheme + "://" + u.Host, Ordering: ordering, Candidate: c, TrapExcluded: excluded}); e != nil {
				return e
			}
			result.Emitted++
			if progress != nil && result.Records%128 == 0 {
				progress(result.Records)
			}
		}
		for _, prefix := range []string{"p", "b", "d", "hs", "fb", "fd", "fhs", "rb", "rd", "rhs", "frb", "frd", "frhs", "retry_ready", "reserved"} {
			options := badger.DefaultIteratorOptions
			options.Prefix = []byte(prefix + "/")
			options.PrefetchValues = false
			iterator := tx.NewIterator(options)
			for iterator.Seek(options.Prefix); iterator.ValidForPrefix(options.Prefix); iterator.Next() {
				if e := ctx.Err(); e != nil {
					iterator.Close()
					return e
				}
				result.ActualIndexes[prefix]++
				if prefix == "p" || prefix == "reserved" {
					continue
				}
				key := string(iterator.Item().Key())
				var uri string
				if e := read(tx, key, &uri); e != nil {
					iterator.Close()
					return e
				}
				var c Candidate
				if e := s.readCandidate(tx, uri, &c); e == badger.ErrKeyNotFound {
					result.StaleIndexes[prefix]++
					continue
				} else if e != nil {
					iterator.Close()
					return e
				}
				valid := false
				if c.Terminal == 0 && (c.State == "pending" || c.State == "reserved") {
					for _, expected := range schedulingKeys(c) {
						if key == expected {
							valid = true
							break
						}
					}
				}
				if !valid {
					result.StaleIndexes[prefix]++
				}
			}
			iterator.Close()
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	result.LogicalSHA256 = hex.EncodeToString(digest.Sum(nil))
	result.Complete = true
	return result, nil
}
