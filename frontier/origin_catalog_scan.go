package frontier

import (
	"context"
	"fmt"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// Keep the original logical-window interface available to custom selectors.
// Origin-aware publication uses the bounded page interface directly instead.
func (s *Store) originCandidateWindow(ctx context.Context, strategy, last string, limit int) ([]Candidate, error) {
	if limit < 1 {
		return []Candidate{}, nil
	}
	out := make([]Candidate, 0, limit)
	seen := map[string]bool{}
	cursor := ScanCursor{}
	diverse := strategy == "host_diverse" || strategy == "adaptive"
	var capacity func(string) (int, error)
	if diverse {
		capacity = func(string) (int, error) { return 1, nil }
	}
	for len(out) < limit {
		page, err := s.ScanOriginPublicationCandidates(ctx, strategy, util.SiteKey(last), cursor, 128, min(128, limit-len(out)), nil, capacity)
		if err != nil {
			return nil, err
		}
		for _, c := range page.Candidates {
			key := c.Request.URI
			if diverse && c.State != "reserved" && c.Request.Attempt == 0 {
				key = util.SiteKey(c.Request.Host)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, c)
			if len(out) == limit {
				break
			}
		}
		if page.Complete {
			break
		}
		cursor = page.Cursor
	}
	return out, nil
}

// Optional native publication path. Custom resources keep their existing
// interfaces. Unselected stores use exactly their existing scanner.
func (s *Store) ScanOriginPublicationCandidates(ctx context.Context, strategy string, last string, cursor ScanCursor, limit, wanted int, ready func(message.FetcherRequest) (bool, error), capacity func(string) (int, error)) (CandidatePage, error) {
	if !s.originCatalogSelected.Load() {
		return s.ScanPublicationCandidates(ctx, strategy, cursor, limit, ready)
	}
	page := CandidatePage{Cursor: cursor}
	if limit < 1 || wanted < 1 {
		return page, fmt.Errorf("origin candidate limits must be positive")
	}
	activeRepeated := false
	if s.repeatedSettings().Mode == "deprioritize" {
		if err := s.selectionView(func(tx *badger.Txn) error {
			var routing RepeatedRouting
			if err := repeatedRead(tx, "repeated/routing", &routing); err != nil {
				return err
			}
			activeRepeated = routing.Ready
			return nil
		}); err != nil {
			return page, err
		}
	}
	merged := !activeRepeated
	if cursor.OriginFormat != originCatalogFormat || cursor.OriginMerged != merged {
		page.Cursor = ScanCursor{OriginFormat: originCatalogFormat, OriginMerged: merged}
		if strategy == "host_diverse" || strategy == "adaptive" {
			page.Cursor.OriginStart = last
			if last != "" {
				for class := byte(0); class < 2; class++ {
					page.Cursor.OriginAfter[class] = string(catalogReadyPrefix(class, 'h')) + last + "\x01"
				}
			}
		}
	}
	now := s.clockNow().UnixNano()
	// Durable reserved recovery uses exact message identities, including work
	// already owned by a full origin. It must not use new-work capacity hints.
	reservedCursor := ScanCursor{After: [3]string{page.Cursor.After[0]}, Done: [3]bool{page.Cursor.Done[0], true, true}}
	reserved, err := s.scanOriginReserved(ctx, reservedCursor, max(1, min(limit, wanted/4)), ready)
	if err != nil {
		return page, err
	}
	page.Cursor.After[0], page.Cursor.Done[0] = reserved.Cursor.After[0], reserved.Cursor.Done[0]
	page.Candidates = reserved.Candidates
	page.Trapped = reserved.Trapped
	page.Excluded = reserved.Excluded
	page.Inspected = reserved.Inspected
	page.Cooling = reserved.Cooling
	page.HostDeferred = reserved.HostDeferred
	page.PolicyDeferred = reserved.PolicyDeferred
	remaining := limit - page.Inspected
	retryBudget := 0
	if s.params.Retry != nil {
		retryBudget = min(remaining, max(1, int(float64(remaining)*s.params.Retry.Share)))
	}
	freshBudget := remaining - retryBudget
	repeatedBudget := freshBudget / 2
	if share := s.RepeatedAdmissionShare(); share > 0 {
		repeatedBudget = max(1, freshBudget*share/100)
	}
	budgets := [4]int{freshBudget - repeatedBudget, repeatedBudget, retryBudget / 2, retryBudget - retryBudget/2}
	if merged {
		budgets = [4]int{freshBudget, 0, retryBudget, 0}
	}
	model := originCatalogModel{db: s.db, view: s.selectionView, policy: s.policy, mergeRepeated: merged}
	trappedSites := map[string]bool{}
	model.skipSite = func(site string) bool { return len(page.Trapped) >= 128 && trappedSites[site] }
	model.filter = func(tx *badger.Txn, c Candidate) (bool, bool, error) {
		if s.trapBlocked(tx, c.Request.URI) {
			trappedSites[util.SiteKey(c.Request.Host)] = true
			if len(page.Trapped) < 128 {
				page.Trapped = append(page.Trapped, c)
				return false, true, nil
			}
			return false, false, nil
		}
		if util.URLFileExcluded(c.Request.URI, s.params.ExcludedExtensions) {
			page.Excluded = append(page.Excluded, c)
			return false, true, nil
		}
		if capacity == nil && ready != nil {
			eligible, err := ready(c.Request)
			if err != nil {
				return false, false, err
			}
			if !eligible {
				page.HostDeferred++
				return false, false, nil
			}
		}
		return true, false, nil
	}
	for _, class := range []byte{2, 3, 0, 1} {
		if merged && class%2 == 1 {
			page.Cursor.OriginDone[class] = true
			continue
		}
		if class >= 2 && s.params.Retry == nil {
			page.Cursor.OriginDone[class] = true
			continue
		}
		if page.Cursor.OriginDone[class] || page.Inspected >= limit {
			continue
		}
		budget := min(limit-page.Inspected, max(1, budgets[class]))
		var capacityErr error
		credits := func(origin string) int {
			if capacity == nil {
				return wanted
			}
			n, err := capacity(origin)
			if err != nil {
				capacityErr = err
				return 0
			}
			return min(wanted, max(0, n))
		}
		returned := 0
		for budget > 0 && returned < wanted {
			position := catalogScanPosition{After: page.Cursor.OriginAfter[class]}
			if class < 2 && page.Cursor.OriginStart != "" && page.Cursor.OriginWrapped[class] {
				position.EndBefore = string(catalogReadyPrefix(class, 'h')) + page.Cursor.OriginStart + "\x01"
			}
			headsStarted := time.Now()
			rows, inspected, err := model.window(ctx, strategy, class, now, wanted-returned, budget, credits, &position)
			s.publisherDuration("publisher_origin_heads", time.Since(headsStarted))
			if err != nil {
				return page, err
			}
			if capacityErr != nil {
				return page, capacityErr
			}
			page.Cursor.OriginAfter[class], page.Cursor.OriginDone[class] = position.After, position.Complete
			page.Inspected += inspected
			page.HostDeferred += position.HostDeferred
			page.Cooling += position.Cooling
			page.PolicyDeferred += position.ProtectionDeferred
			s.publicationMetric("policy_deferred_origins", int64(position.ProtectionDeferred))
			if merged {
				for n := range rows {
					rows[n].Repeated = false
				}
			}
			page.Candidates = append(page.Candidates, rows...)
			returned += len(rows)
			budget -= inspected
			if class < 2 && position.Complete && page.Cursor.OriginStart != "" && !page.Cursor.OriginWrapped[class] {
				page.Cursor.OriginWrapped[class] = true
				page.Cursor.OriginAfter[class] = ""
				page.Cursor.OriginDone[class] = false
				continue
			}
			break
		}
	}
	page.Complete = page.Cursor.Done[0]
	for _, done := range page.Cursor.OriginDone {
		page.Complete = page.Complete && done
	}
	return page, nil
}
