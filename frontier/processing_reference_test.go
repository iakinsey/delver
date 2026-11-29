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
	"strconv"
	"strings"
)

// Frozen pre-optimization selection oracle. Keep ordering and cursor rules
// independent of the optimized implementation for differential regressions.
func legacyRepeatedDiscoveryWindow(s *Store, tx *badger.Txn, limit int) ([]discoveryEntry, bool, error) {
	var state RepeatedRouting
	if e := repeatedRead(tx, "repeated/routing", &state); e != nil {
		return nil, false, e
	}
	if !state.Ready || s.repeatedSettings().Mode != "deprioritize" {
		return nil, false, nil
	}
	lists := [2][]discoveryEntry{}
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	for class := 0; class < 2; class++ {
		prefix := fmt.Sprintf("repeated/ready/%d/", class)
		opts.Prefix = []byte(prefix)
		var cursor string
		if e := repeatedRead(tx, fmt.Sprintf("repeated/stage_cursor/%d", class), &cursor); e != nil {
			return nil, false, e
		}
		it := tx.NewIterator(opts)
		cursorKey, cursorBit := cursor, -1
		if parts := strings.Split(cursor, "|"); len(parts) == 2 {
			cursorKey = parts[0]
			cursorBit, _ = strconv.Atoi(parts[1])
		}
		chunks := 0
		scan := func(start string, wrap bool) error {
			for it.Seek([]byte(start)); it.ValidForPrefix([]byte(prefix)) && len(lists[class]) < limit && chunks < limit; it.Next() {
				key := string(it.Item().Key())
				if wrap && cursorKey != "" && key > cursorKey {
					break
				}
				chunks++
				suffix := strings.TrimPrefix(key, prefix)
				digest, first, e := chunkIdentity("discovery/" + suffix)
				if e != nil {
					return e
				}
				var c repeatedChunk
				if e := repeatedRead(tx, "repeated/chunk/"+suffix, &c); e != nil {
					return e
				}
				bits := c.Normal
				if class == 1 {
					bits = c.Repeated
				}
				for i := 0; i < 128 && len(lists[class]) < limit; i++ {
					if key == cursorKey && ((!wrap && i <= cursorBit) || (wrap && i > cursorBit)) {
						continue
					}
					if !bitHas(bits, i) {
						continue
					}
					k := fmt.Sprintf("staged/%s/%08d", digest, first+i)
					entry := discoveryEntry{key: k, route: fmt.Sprintf("%s|%03d", key, i), routeClass: class, repeated: class == 1}
					if e := read(tx, k, &entry.request); e == badger.ErrKeyNotFound {
						entry.stale = true
					} else if e != nil {
						return e
					}
					lists[class] = append(lists[class], entry)
				}
			}
			return nil
		}
		if cursorKey != "" {
			if e := scan(cursorKey, false); e != nil {
				it.Close()
				return nil, false, e
			}
		}
		if len(lists[class]) < limit {
			if e := scan(prefix, cursorKey != ""); e != nil {
				it.Close()
				return nil, false, e
			}
		}

		it.Close()
	}
	var step uint64
	if e := repeatedRead(tx, "repeated/stage_step", &step); e != nil {
		return nil, false, e
	}
	var deferred uint64
	if e := repeatedRead(tx, "repeated/stage_deferral_step", &deferred); e != nil {
		return nil, false, e
	}
	step += deferred
	out := make([]discoveryEntry, 0, limit)
	positions := [2]int{}
	for len(out) < limit {
		class := 0
		if repeatedTurn(step, s.repeatedSettings().AdmissionShare) {
			class = 1
		}
		if positions[class] >= len(lists[class]) {
			class = 1 - class
		}
		if positions[class] >= len(lists[class]) {
			break
		}
		out = append(out, lists[class][positions[class]])
		positions[class]++
		step++
	}
	return out, true, nil
}

// Frozen pre-optimization purge oracle for complete logical-state comparison.
func legacyPurgeMatching(s *Store, ctx context.Context, match func(string) bool) error {
	if err := s.purgeRepeated(ctx, match); err != nil {
		return err
	}
	for _, prefix := range []string{"u/", "staged/", "revisit/", "e/", "retry/", "trap/", "cool/", "failures/", "reward/", "site_reward/", "budget/site/", "site_pending/"} {
		cursor := ""
		for {
			if e := ctx.Err(); e != nil {
				return e
			}
			count := 0
			last := cursor
			s.mu.Lock()
			e := s.update(func(tx *badger.Txn) error {
				opts := badger.DefaultIteratorOptions
				opts.PrefetchValues = false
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
					case "u/":
						var c Candidate
						if e := read(tx, key, &c); e != nil {
							return e
						}
						if !match(c.Request.URI) {
							if clearProtectedRequestReferences(&c.Request, match) {
								if c.State == "pending" || c.State == "reserved" {
									if e := schedule(tx, c, true); e != nil {
										return e
									}
								}
								c.NormalPinned = true
								c.Repeated = false
								if e := write(tx, key, c); e != nil {
									return e
								}
								if c.State == "pending" || c.State == "reserved" {
									if e := schedule(tx, c, false); e != nil {
										return e
									}
								}
							}
							continue
						}
						if e := schedule(tx, c, true); e != nil {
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
						if e := tx.Delete([]byte(key)); e != nil {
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
							clean, e = json.Marshal(remaining)
							if e != nil {
								return e
							}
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
			})
			s.mu.Unlock()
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
	return e
}
