package frontier

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
	"net"
	"strings"
)

func clearProtectedRequestReferences(request *message.FetcherRequest, match func(string) bool) bool {
	changed := false
	if request.ScopeRoot != "" && match(request.ScopeRoot) {
		request.ScopeRoot = ""
		changed = true
	}
	if request.Origin != "" && match(request.Origin) {
		request.Origin = ""
		changed = true
	}
	return changed
}

// Purge predicates describe an immutable captured target set, not live policy.
// Repeated metadata field names, origins and sites otherwise undergo the same
// URL normalization thousands of times. Bound both entry count and key length;
// the cache belongs only to this scan and is never used at a write fence.
func memoizePurgeMatch(match func(string) bool) func(string) bool {
	cache := make(map[string]bool)
	return func(raw string) bool {
		if matched, ok := cache[raw]; ok {
			return matched
		}
		matched := match(raw)
		if len(cache) < 1024 && len(raw) <= 512 {
			// References may pass a small substring of a much larger diagnostic.
			// Copy it so the length bound also bounds retained backing storage.
			cache[strings.Clone(raw)] = matched
		}
		return matched
	}
}

// PurgeMatching uses seek continuations rather than retaining the frontier.
func (s *Store) PurgeMatching(ctx context.Context, match func(string) bool) error {
	s.invalidateSchedulingSpans()
	match = memoizePurgeMatch(match)
	if err := s.purgeRepeated(ctx, match); err != nil {
		return err
	}
	for _, prefix := range []string{"u/", "mc/url/", "staged/", "revisit/", "e/", "retry/", "trap/", "cool/", "failures/", "reward/", "site_reward/", "budget/site/", "site_pending/", message.AnalysisCompletionPrefix} {
		cursor := ""
		for {
			if e := ctx.Err(); e != nil {
				return e
			}
			count := 0
			last := cursor
			scan := func(tx *badger.Txn) error {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
				opts.Prefix = []byte(prefix)
				it := tx.NewIterator(opts)
				defer it.Close()
				start := prefix
				if cursor != "" {
					start = cursor + "\x00"
				}
				for it.Seek([]byte(start)); it.ValidForPrefix([]byte(prefix)) && count < 128; it.Next() {
					key := string(it.Item().Key())
					last = key
					count++
					switch prefix {
					case message.AnalysisCompletionPrefix:
						var c message.AnalysisCompletion
						if e := read(tx, key, &c); e != nil {
							return e
						}
						if e := c.Validate(); e != nil {
							return e
						}
						if match(c.URI) || c.EffectiveURI != "" && match(c.EffectiveURI) {
							if e := tx.Delete([]byte(key)); e != nil {
								return e
							}
						}
					case "u/", "mc/url/":
						var c Candidate
						if e := readStored(tx, key, &c); e != nil {
							return e
						}
						if prefix == "u/" {
							state, e := readOriginCatalogMigration(tx)
							if e != nil {
								return e
							}
							if state.Primary {
								var current Candidate
								if e := s.readCandidate(tx, c.Request.URI, &current); e == nil {
									c = current
									// The canonical record is authoritative. Retire this
									// redundant copy even if an earlier pass already
									// sanitized its current counterpart; otherwise old
									// references survive until payload compaction ends.
									if e := tx.Delete([]byte(key)); e != nil {
										return e
									}
								} else if e != badger.ErrKeyNotFound {
									return e
								}
							}
						}
						if !match(c.Request.URI) {
							if clearProtectedRequestReferences(&c.Request, match) {
								if c.State == "pending" || c.State == "reserved" {
									if e := s.schedule(tx, c, true); e != nil {
										return e
									}
								}
								c.NormalPinned = true
								c.Repeated = false
								if e := s.writeCandidate(tx, c); e != nil {
									return e
								}
								if c.State == "pending" || c.State == "reserved" {
									if e := s.schedule(tx, c, false); e != nil {
										return e
									}
								}
							}
							continue
						}
						if e := s.schedule(tx, c, true); e != nil {
							return e
						}
						if e := tx.Delete([]byte(index(c))); e != nil {
							return e
						}
						if c.State == "reserved" {
							if e := tx.Delete([]byte(fmt.Sprintf("reserved/%020d/%s", c.Sequence, c.Request.URI))); e != nil {
								return e
							}
							if e := increment(tx, "meta/reserved", -1); e != nil {
								return e
							}
						}
						if c.State == "trap_parked" {
							if e := increment(tx, "meta/trap_parked", -1); e != nil {
								return e
							}
						}
						if c.Terminal == 0 && c.State != "trap_parked" {
							if e := increment(tx, "meta/pending", -1); e != nil {
								return e
							}
							if e := increment(tx, "site_pending/"+site.Key(c.Request.Host), -1); e != nil {
								return e
							}
						}
						if c.State == "retry_wait" {
							if e := increment(tx, "meta/retry_pending", -1); e != nil {
								return e
							}
						}
						if e := s.deleteCandidate(tx, c.Request.URI); e != nil {
							return e
						}
					case "staged/":
						var r message.FetcherRequest
						if e := read(tx, key, &r); e != nil {
							return e
						}
						if match(r.URI) {
							if _, e := s.ackDiscovery(tx, discoveryEntry{key: key, request: r, purgeReceipt: true}); e != nil {
								return e
							}
						} else if clearProtectedRequestReferences(&r, match) {
							if e := write(tx, key, r); e != nil {
								return e
							}
						}
					case "revisit/", "e/", "retry/":
						if prefix == "revisit/" {
							var raw []byte
							if err := it.Item().Value(func(b []byte) error { raw = append([]byte{}, b...); return nil }); err != nil {
								return err
							}
							clean, changed, err := protection.SanitizeJSON(raw, match)
							if err != nil {
								return err
							}
							if changed {
								if clean == nil {
									if err = tx.Delete([]byte(key)); err != nil {
										return err
									}
								} else {
									if err = tx.Set([]byte(key), clean); err != nil {
										return err
									}
								}
							}
						}
						at := strings.Index(key, "http")
						if at >= 0 && match(key[at:]) {
							if e := tx.Delete([]byte(key)); e != nil {
								return e
							}
						}
					case "trap/":
						if strings.HasPrefix(key, "trap/staged/") {
							var request message.FetcherRequest
							if e := read(tx, key, &request); e != nil {
								return e
							}
							if match(request.URI) {
								original, e := parkedDiscoveryKey(key)
								if e != nil {
									return e
								}
								if e = s.finishDiscoveryReceipt(tx, original, true); e != nil {
									return e
								}
								if e = tx.Delete([]byte(key)); e != nil {
									return e
								}
								if e = increment(tx, "meta/trap_parked", -1); e != nil {
									return e
								}
								var cursor string
								if e = read(tx, "meta/parked_staged_cursor", &cursor); e != nil && e != badger.ErrKeyNotFound {
									return e
								}
								if strings.HasPrefix(cursor, "trap/staged/"+site.Key(request.URI)+"/") {
									if e = tx.Delete([]byte("meta/parked_staged_cursor")); e != nil {
										return e
									}
								}
							} else if clearProtectedRequestReferences(&request, match) {
								if e := write(tx, key, request); e != nil {
									return e
								}
							}
							continue
						}
						if at := strings.Index(key, "http"); at >= 0 && match(key[at:]) {
							if e := tx.Delete([]byte(key)); e != nil {
								return e
							}
							continue
						}
						var raw []byte
						if e := it.Item().Value(func(b []byte) error { raw = append([]byte{}, b...); return nil }); e != nil {
							return e
						}
						decoded, decodeErr := decodeStored(key, raw)
						if decodeErr != nil {
							return decodeErr
						}
						raw = decoded
						clean, changed, e := protection.SanitizeJSON(raw, match)
						if e != nil {
							return e
						}

						if changed && strings.HasPrefix(key, "trap/family/") {
							var old, remaining TrapFamily
							if e = json.Unmarshal(raw, &old); e != nil {
								return e
							}
							if clean != nil {
								if e = json.Unmarshal(clean, &remaining); e != nil {
									return e
								}
							}
							if len(remaining.Observations) == 0 {
								for band := 0; band < 16 && len(old.Signature) == 64; band++ {
									index := fmt.Sprintf("trap/band/%02d/%016x%016x%016x%016x/%s", band, old.Signature[band*4], old.Signature[band*4+1], old.Signature[band*4+2], old.Signature[band*4+3], old.ID)
									if e = tx.Delete([]byte(index)); e != nil {
										return e
									}
								}
								if e = tx.Delete([]byte(key)); e != nil {
									return e
								}
								continue
							}
							remaining.URLs = nil
							parts := strings.Split(key, "/")
							if len(parts) > 2 && match(site.HTTPURL(parts[2])) {
								if e = tx.Delete([]byte(key)); e != nil {
									return e
								}
							} else if e = s.writeTrapFamily(tx, key, remaining); e != nil {
								return e
							}
							continue
						}
						parts := strings.Split(key, "/")
						if len(parts) > 2 && match(site.HTTPURL(parts[2])) {
							if e := tx.Delete([]byte(key)); e != nil {
								return e
							}
						} else if changed {
							if clean == nil {
								if e := tx.Delete([]byte(key)); e != nil {
									return e
								}
							} else if encoded, e := encodeStored(key, clean); e != nil {
								return e
							} else if e := tx.Set([]byte(key), encoded); e != nil {
								return e
							}
						}
					default:
						if match(site.HTTPURL(strings.TrimPrefix(key, prefix))) {
							if e := tx.Delete([]byte(key)); e != nil {
								return e
							}
						}
					}
				}
				return nil
			}
			e := s.purgeChunk(scan, func() { count, last = 0, cursor })
			if e != nil {
				return e
			}
			cursor = last
			protection.CleanupScanned(ctx, int64(count))
			if count < 128 {
				break
			}
		}
	}

	// This seek cursor contains a site key. Rewinding it preserves restoration
	// semantics and prevents a deleted site surviving as cursor metadata.
	s.mu.Lock()
	e := s.update(func(tx *badger.Txn) error {
		var cursor string
		if e := read(tx, "meta/park_cursor", &cursor); e != nil && e != badger.ErrKeyNotFound {
			return e
		}
		for _, part := range strings.Split(cursor, "/") {
			if (strings.Contains(part, ".") || net.ParseIP(part) != nil) && match(site.HTTPURL(part)) {
				return tx.Delete([]byte("meta/park_cursor"))
			}
		}
		return nil
	})
	s.mu.Unlock()
	if e != nil {
		return e
	}
	if err := s.purgeOriginCatalog(ctx, match); err != nil {
		return err
	}
	return s.rebuildSchedulingSpans(ctx)
}

func (s *Store) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	match = memoizePurgeMatch(match)
	cursor := ""
	for {
		n := 0
		err := s.view(func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			defer it.Close()
			start := cursor
			if cursor != "" {
				start += "\x00"
			}
			for it.Seek([]byte(start)); it.Valid() && n < 128; it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				key := string(it.Item().Key())
				cursor = key
				n++
				sitePrefix := key
				if separator := strings.Index(key, "://"); separator >= 0 {
					start := strings.LastIndexByte(key[:separator], '/') + 1
					scheme := key[start:separator]
					if strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https") {
						if match(key[start:]) {
							return fmt.Errorf("matching frontier key remains")
						}
						// A URL's path, query and fragment are not host-index fields.
						// Inspect its destination through match, and only preceding
						// index components as standalone canonical sites.
						sitePrefix = key[:start]
					}
				}
				for _, part := range strings.Split(sitePrefix, "/") {
					if (strings.Contains(part, ".") || net.ParseIP(part) != nil) && match(site.HTTPURL(part)) {
						return fmt.Errorf("matching frontier site key remains")
					}
				}
				if e := it.Item().Value(func(raw []byte) error {
					decoded, e := decodeStored(key, raw)
					if e != nil {
						return e
					}
					raw = decoded
					if !json.Valid(raw) {
						return nil
					}
					_, changed, e := protection.SanitizeJSON(raw, match)
					if e != nil {
						return e
					}
					if changed {
						return fmt.Errorf("matching frontier value remains")
					}
					return nil
				}); e != nil {
					return e
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		protection.CleanupScanned(ctx, int64(n))
		if n < 128 {
			return nil
		}
	}
}
