package frontiercodec

import (
	"context"
	"errors"
	"sort"
	"strconv"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

const residentScanFormat = 201

func (s *ResidentFrontier) Candidates(ctx context.Context, strategy, last string, limit int) ([]frontier.Candidate, error) {
	page, err := s.scanResident(ctx, strategy, last, frontier.ScanCursor{}, limit, limit, nil, nil)
	return page.Candidates, err
}
func (s *ResidentFrontier) ScanCandidates(ctx context.Context, strategy string, cursor frontier.ScanCursor, limit int) (frontier.CandidatePage, error) {
	return s.scanResident(ctx, strategy, "", cursor, limit, limit, nil, nil)
}
func (s *ResidentFrontier) ScanOriginPublicationCandidates(ctx context.Context, strategy, last string, cursor frontier.ScanCursor, limit, wanted int, ready func(message.FetcherRequest) (bool, error), capacity func(string) (int, error)) (frontier.CandidatePage, error) {
	return s.scanResident(ctx, strategy, last, cursor, limit, wanted, ready, capacity)
}
func (s *ResidentFrontier) RepeatedAdmissionShare() int {
	if s.params.RepeatedPages == nil || s.params.RepeatedPages.Mode != "deprioritize" {
		return 0
	}
	return s.params.RepeatedPages.AdmissionShare
}
func (s *ResidentFrontier) scanResident(ctx context.Context, strategy, last string, cursor frontier.ScanCursor, limit, wanted int, ready func(message.FetcherRequest) (bool, error), capacity func(string) (int, error)) (page frontier.CandidatePage, err error) {
	page.Cursor = cursor
	if err = s.healthError(); err != nil {
		return
	}
	if limit < 1 || wanted < 1 {
		return page, errorsLimit
	}
	limit = min(128, limit)
	wanted = min(128, wanted)
	stream := "b"
	switch strategy {
	case "breadth_first":
	case "depth_first":
		stream = "d"
	case "host_diverse", "adaptive":
		stream = "h"
	default:
		return page, errors.New("unsupported traversal strategy")
	}
	if cursor.OriginFormat != 0 && cursor.OriginFormat != residentScanFormat {
		return page, errors.New("candidate cursor belongs to another frontier")
	}
	var epoch uint64
	if cursor.OriginFormat == 0 {
		epoch = s.epoch.Add(1)
		page.Cursor.OriginStart = strconv.FormatUint(epoch, 10)
	} else {
		epoch, err = strconv.ParseUint(cursor.OriginStart, 10, 64)
		if err != nil {
			return
		}
	}
	page.Cursor.OriginFormat = residentScanFormat
	// Admission checks happen before full request materialization. Pacing and
	// HTTP gates remain authoritative; no permit or queue lease is reserved here.
	originCapacity := func(origin string) (int, error) {
		if e := s.policy.CheckOrigin(origin + "/"); errors.Is(e, protection.ErrBlocked) {
			return 0, nil
		} else if e != nil {
			return 0, e
		}
		if capacity != nil {
			return capacity(origin)
		}
		return wanted, nil
	}
	allowed := func(c frontier.Candidate) (bool, error) {
		if e := s.policy.Check(c.Request.URI); errors.Is(e, protection.ErrBlocked) {
			page.PolicyDeferred++
			return false, nil
		} else if e != nil {
			return false, e
		}
		if util.URLFileExcluded(c.Request.URI, s.params.ExcludedExtensions) {
			page.Excluded = append(page.Excluded, c)
			return false, nil
		}
		if ready != nil {
			ok, e := ready(c.Request)
			if e == nil && !ok {
				page.HostDeferred++
			}
			return ok, e
		}
		return true, nil
	}
	groups := make([][]residentReadyRequest, 5)
	more := false
	for _, actor := range s.actors {
		if err = ctx.Err(); err != nil {
			return
		}
		// Reservations are recovery deliveries, not a new scheduling turn.
		var recovery residentRequestSelection
		recovery, err = actor.reservedReady(ctx, limit)
		if err != nil {
			return
		}
		more = more || recovery.More
		reservedUsed := map[string]int{}
		for _, selected := range recovery.selected {
			page.Inspected++
			var n int
			n, err = originCapacity(selected.origin)
			if err != nil {
				return
			}
			if reservedUsed[selected.origin] >= n {
				page.HostDeferred++
				more = true
				continue
			}
			reservedUsed[selected.origin]++
			selected.actor = actor
			groups[0] = append(groups[0], selected)
		}
		for class := 0; class < 4; class++ {
			key := stream
			if class >= 2 {
				key = "t"
			}
			var result residentRequestSelection
			result, err = actor.selectRequests(ctx, residentQuery{strategy: residentStrategy(key), class: class, limit: limit, afterSite: last, epoch: epoch, now: s.now().UnixNano(), originCapacity: originCapacity})
			if err != nil {
				return
			}
			page.Inspected += result.Origins + result.Inspected
			page.Cooling += result.Cooling
			page.PolicyDeferred += result.PolicyDeferred
			page.HostDeferred += result.HostDeferred
			more = more || result.More
			for _, selected := range result.selected {
				selected.actor = actor
				groups[class+1] = append(groups[class+1], selected)
			}
		}
	}
	less := func(a, b residentReadyRequest) bool {
		ar, br := a.current, b.current
		if a.retry && b.retry {
			if ar.Sequence != br.Sequence {
				return ar.Sequence < br.Sequence
			}
			return ar.ID < br.ID
		}
		if stream == "h" {
			as, bs := ar.Site, br.Site
			if last != "" && (as > last) != (bs > last) {
				return as > last
			}
			if as != bs {
				return as < bs
			}
		}
		if a.depth != b.depth {
			if stream == "d" {
				return a.depth > b.depth
			}
			return a.depth < b.depth
		}
		if ar.Sequence != br.Sequence {
			if stream == "d" {
				return ar.Sequence > br.Sequence
			}
			return ar.Sequence < br.Sequence
		}
		return ar.ID < br.ID
	}
	for i := range groups {
		sort.Slice(groups[i], func(a, b int) bool { return less(groups[i][a], groups[i][b]) })
	}
	// Keep each scheduling stream represented in the bounded worker window;
	// the existing publisher selects retry/repeated shares and borrows capacity.
	positions := make([]int, len(groups))
	seen := map[int64]bool{}
	payloads := 0
	for len(page.Candidates) < wanted && payloads < limit {
		progress := false
		for group := range groups {
			if len(page.Candidates) >= wanted || payloads >= limit {
				break
			}
			if positions[group] >= len(groups[group]) {
				continue
			}
			current := groups[group][positions[group]]
			positions[group]++
			progress = true
			if seen[current.current.ID] {
				continue
			}
			seen[current.current.ID] = true
			var materialized ResidentCurrent
			payloads++
			materialized, err = current.actor.materializeRequest(ctx, current.current)
			if errors.Is(err, ErrReadChanged) || errors.Is(err, ErrNotFound) {
				more = true
				err = nil
				continue
			}
			if errors.Is(err, protection.ErrBlocked) {
				page.PolicyDeferred++
				more = true
				err = nil
				continue
			}
			if err != nil {
				return
			}
			var ok bool
			ok, err = allowed(materialized.Record.Candidate)
			if err != nil {
				return
			}
			if !ok {
				more = true
				continue
			}
			page.Candidates = append(page.Candidates, materialized.Record.Candidate)
		}
		if !progress {
			break
		}
	}
	for i := range groups {
		more = more || positions[i] < len(groups[i])
	}
	if s.detector != nil && len(page.Candidates) > 0 {
		uris := make([]string, len(page.Candidates))
		for i, c := range page.Candidates {
			uris[i] = c.Request.URI
		}
		var blocked []bool
		blocked, err = s.detector.EvidenceTrapExclusions(ctx, uris)
		if err != nil {
			return
		}
		kept := page.Candidates[:0]
		for i, c := range page.Candidates {
			if blocked[i] {
				page.Trapped = append(page.Trapped, c)
			} else {
				kept = append(kept, c)
			}
		}
		page.Candidates = kept
	}
	page.Complete = !more
	return
}
