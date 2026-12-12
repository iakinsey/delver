package frontier

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

func (s *Store) ScanCandidates(ctx context.Context, strategy string, cursor ScanCursor, limit int) (CandidatePage, error) {
	return s.ScanPublicationCandidates(ctx, strategy, cursor, limit, nil)
}

// Optional native publication capability. Capacity is checked before skipping a
// canonical site, so a busy origin cannot hide its runnable sibling origins.
func (s *Store) ScanPublicationCandidates(ctx context.Context, strategy string, cursor ScanCursor, limit int, ready func(message.FetcherRequest) (bool, error)) (CandidatePage, error) {
	if s.originCatalogSelected.Load() {
		return s.ScanOriginPublicationCandidates(ctx, strategy, "", cursor, limit, limit, ready, nil)
	}
	if !s.hasRepeated.Load() {
		return s.scanLegacyCandidates(ctx, strategy, cursor, limit, ready)
	}
	return s.scanRepeatedCandidates(ctx, strategy, cursor, limit, true, ready)
}

// The legacy Candidates API retains a logical result window. Native publishers
// use ScanCandidates with bounded current-record windows and continuation.
func (s *Store) scanRepeatedCandidates(ctx context.Context, strategy string, cursor ScanCursor, limit int, physical bool, admission ...func(message.FetcherRequest) (bool, error)) (CandidatePage, error) {
	page := CandidatePage{Cursor: cursor}
	var firstReady time.Time
	defer func() {
		if !firstReady.IsZero() {
			s.publisherDuration("publisher_scan_after_ready", time.Since(firstReady))
		}
	}()
	if limit < 1 {
		return page, fmt.Errorf("candidate scan limit must be positive")
	}
	err := s.view(func(tx *badger.Txn) error {
		prefix := "b/"
		diverse := strategy == "host_diverse" || strategy == "adaptive"
		if strategy == "depth_first" {
			prefix = "d/"
		} else if diverse {
			prefix = "hs/"
		}
		repeatedPrefix := "r" + prefix
		if s.params.Retry != nil {
			prefix = "f" + prefix
			repeatedPrefix = "f" + repeatedPrefix
		}
		prefixes := [4]string{"reserved/", "retry_ready/", prefix, repeatedPrefix}
		after := [4]string{cursor.After[0], cursor.After[1], cursor.After[2], cursor.RepeatedAfter}
		done := [4]bool{cursor.Done[0], cursor.Done[1], cursor.Done[2], cursor.RepeatedDone}
		defer func() {
			copy(page.Cursor.After[:], after[:3])
			copy(page.Cursor.Done[:], done[:3])
			page.Cursor.RepeatedAfter = after[3]
			page.Cursor.RepeatedDone = done[3]
		}()
		if s.params.Retry == nil {
			done[1] = true
		}

		for stream, key := range []string{"meta/reserved"} {
			empty, err := emptySchedulingCounter(tx, key)
			if err != nil {
				return err
			}
			if empty {
				done[stream] = true
			}
		}
		var state RepeatedRouting
		if e := repeatedRead(tx, "repeated/routing", &state); e != nil {
			return e
		}
		active := s.repeatedSettings().Mode == "deprioritize" && state.Ready
		seen := map[string]bool{}
		cooling := map[string]bool{}
		emptySites := map[string]bool{}
		skippedSites, tombstones := int64(0), int64(0)
		defer func() {
			s.publicationMetric("empty_sites_skipped", skippedSites)
			s.publicationMetric("candidate_tombstones", tombstones)
		}()
		now := s.clockNow().UnixNano()
		spans := [4]schedulingSpan{}
		bounded := [4]bool{}
		if len(admission) > 0 && admission[0] != nil {
			for stream, prefix := range prefixes {
				spans[stream], bounded[stream] = s.schedulingSpan(tx, prefix)
			}
		}
		its := [4]*badger.Iterator{}
		var scanTimes [4]time.Duration
		defer func() { s.publisherScanTimings(scanTimes) }()
		get := func(stream int) *badger.Iterator {
			if its[stream] != nil {
				return its[stream]
			}
			started := time.Now()
			defer func() { scanTimes[stream] += time.Since(started) }()
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			opts.AllVersions = physical
			opts.Prefix = []byte(prefixes[stream])
			it := tx.NewIterator(opts)
			its[stream] = it
			start := prefixes[stream]
			if after[stream] != "" {
				start = after[stream] + "\x00"
			}
			if bounded[stream] && start < spans[stream].first {
				start = spans[stream].first
			}
			it.Seek([]byte(start))
			return it
		}
		defer func() {
			for _, it := range its {
				if it != nil {
					it.Close()
				}
			}
		}()
		valid := func(stream int) bool {
			if done[stream] {
				return false
			}
			if bounded[stream] && (spans[stream].first == "" || after[stream] != "" && after[stream]+"\x00" > spans[stream].last) {
				done[stream] = true
				return false
			}
			it := get(stream)
			if !it.ValidForPrefix([]byte(prefixes[stream])) || bounded[stream] && string(it.Item().Key()) > spans[stream].last {
				done[stream] = true
				return false
			}
			return true
		}
		visit := func(stream int) error {
			started := time.Now()
			defer func() { scanTimes[stream] += time.Since(started) }()
			it := get(stream)
			key := string(it.Item().Key())
			after[stream] = key
			page.Inspected++
			if diverse && stream >= 2 {
				end, empty, err := emptySchedulingSite(tx, key, prefixes[stream], emptySites)
				if err != nil {
					return err
				}
				if empty {
					skippedSites++
					after[stream] = end
					it.Seek([]byte(end))
					return nil
				}
			}
			if it.Item().IsDeletedOrExpired() {
				tombstones++
				nextPhysicalKey(it, key)
				return nil
			}
			var uri string
			if stream >= 2 {
				var err error
				uri, err = schedulingURI(key, prefixes[stream], diverse)
				if err != nil {
					return err
				}
				blocked, err := coolingURI(tx, uri, now, cooling)
				if err != nil {
					return err
				}
				if blocked {
					page.Cooling++
					nextPhysicalKey(it, key)
					return nil
				}
			} else if e := read(tx, key, &uri); e != nil {
				return e
			}
			var c Candidate
			if e := s.readCandidate(tx, uri, &c); e == badger.ErrKeyNotFound {
				nextPhysicalKey(it, key)
				return nil
			} else if e != nil {
				return e
			}
			eligible := stream == 0 && c.State == "reserved" || stream != 0 && c.State == "pending"
			if !seen[uri] && eligible {
				seen[uri] = true
				if s.trapBlocked(tx, c.Request.URI) {
					page.Trapped = append(page.Trapped, c)
				} else if util.URLFileExcluded(c.Request.URI, s.params.ExcludedExtensions) {
					page.Excluded = append(page.Excluded, c)
				} else {
					blocked := false
					if stream != 0 {
						var known bool
						blocked, known = cooling[c.Request.Host]
						if !known {
							var next int64
							if e := repeatedRead(tx, "cool/"+c.Request.Host, &next); e != nil {
								return e
							}
							blocked = next > now
							cooling[c.Request.Host] = blocked
						}
					}
					if blocked {
						page.Cooling++
					} else {
						if !active {
							c.Repeated = false
						}
						ready, deferred, err := s.publicationCandidateReady(c.Request, admission)
						if err != nil {
							return err
						}
						if !ready {
							if deferred {
								page.HostDeferred++
							}
							nextPhysicalKey(it, key)
							return nil
						}
						if firstReady.IsZero() {
							firstReady = time.Now()
						}
						page.Candidates = append(page.Candidates, c)
						if diverse && stream >= 2 {
							parts := strings.SplitN(strings.TrimPrefix(key, prefixes[stream]), "/", 2)
							after[stream] = prefixes[stream] + parts[0] + "/\xff"
							it.Seek([]byte(after[stream]))
							return nil
						}
					}
				}
			}
			nextPhysicalKey(it, key)
			return nil
		}
		scan := func(stream, budget int) error {
			for n := 0; n < budget && valid(stream); n++ {
				if e := ctx.Err(); e != nil {
					return e
				}
				if e := visit(stream); e != nil {
					return e
				}
			}
			return nil
		}
		reserved := max(1, limit/4)
		if e := scan(0, reserved); e != nil {
			return e
		}
		retry := 0
		if s.params.Retry != nil {
			retry = max(1, int(float64(limit)*s.params.Retry.Share))
		}
		if e := scan(1, min(retry, limit-page.Inspected)); e != nil {
			return e
		}
		for page.Inspected < limit {
			if e := ctx.Err(); e != nil {
				return e
			}
			normal, repeated := valid(2), valid(3)
			if !normal && !repeated {
				break
			}
			stream := 2
			if !normal {
				stream = 3
			} else if repeated {
				if active {
					if repeatedTurn(s.repeatedScanStep.Add(1)-1, s.repeatedSettings().AdmissionShare) {
						stream = 3
					}
				} else {
					// Merge by the original strategy key while observing or restoring.
					a := strings.TrimPrefix(string(get(2).Item().Key()), prefix)
					b := strings.TrimPrefix(string(get(3).Item().Key()), repeatedPrefix)
					if b < a {
						stream = 3
					}
				}
			}
			if e := visit(stream); e != nil {
				return e
			}
		}
		if !valid(2) && !valid(3) {
			if e := scan(0, limit-page.Inspected); e != nil {
				return e
			}
			if e := scan(1, limit-page.Inspected); e != nil {
				return e
			}
		}
		for i := range done {
			valid(i)
		}
		page.Complete = done[0] && done[1] && done[2] && done[3]
		return nil
	})
	return page, err
}
