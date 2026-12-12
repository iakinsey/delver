package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
)

const workerScanFormat = 101

func (s *WorkerStore) Candidates(ctx context.Context, strategy, last string, limit int) ([]frontier.Candidate, error) {
	page, err := s.scan(ctx, strategy, last, frontier.ScanCursor{}, limit, limit, nil, nil)
	return page.Candidates, err
}
func (s *WorkerStore) ScanCandidates(ctx context.Context, strategy string, cursor frontier.ScanCursor, limit int) (frontier.CandidatePage, error) {
	return s.scan(ctx, strategy, "", cursor, limit, limit, nil, nil)
}

func (s *WorkerStore) ScanOriginPublicationCandidates(ctx context.Context, strategy, last string, cursor frontier.ScanCursor, limit, wanted int, ready func(message.FetcherRequest) (bool, error), capacity func(string) (int, error)) (frontier.CandidatePage, error) {
	return s.scan(ctx, strategy, last, cursor, limit, wanted, ready, capacity)
}

func (s *WorkerStore) scan(ctx context.Context, strategy, last string, cursor frontier.ScanCursor, limit, wanted int, ready func(message.FetcherRequest) (bool, error), capacity func(string) (int, error)) (frontier.CandidatePage, error) {
	page := frontier.CandidatePage{Cursor: cursor}
	if err := s.HealthError(); err != nil {
		return page, err
	}
	if limit < 1 || wanted < 1 {
		return page, errorsLimit
	}
	limit = min(128, limit)
	wanted = min(128, wanted)
	if cursor.OriginFormat != 0 && cursor.OriginFormat != workerScanFormat {
		return page, errors.New("candidate cursor belongs to another frontier")
	}
	page.Cursor.OriginFormat = workerScanFormat
	stream := "b"
	if strategy == "depth_first" {
		stream = "d"
	} else if strategy == "host_diverse" || strategy == "adaptive" {
		stream = "h"
	}
	if strategy != "breadth_first" && strategy != "depth_first" && strategy != "host_diverse" && strategy != "adaptive" {
		return page, errors.New("unsupported traversal strategy")
	}
	// This adapter intentionally leaves adaptive ranking with the existing
	// worker Selector. Candidate directory order and metadata remain unchanged.
	var predicateErr error
	admit := func(origin string) bool {
		if capacity == nil {
			return true
		}
		started := time.Now()
		defer func() { s.measurePhase("native_select_capacity", started) }()
		n, err := capacity(origin)
		if err != nil {
			predicateErr = err
			return false
		}
		if n <= 0 {
			page.HostDeferred++
			return false
		}
		return true
	}
	read := func(class int, budget int) error {
		if budget <= 0 || page.Inspected >= limit || len(page.Candidates) >= wanted {
			return nil
		}
		encoded := ""
		done := false
		if class < 0 {
			encoded = page.Cursor.After[0]
			done = page.Cursor.Done[0]
		} else {
			encoded = page.Cursor.OriginAfter[class]
			done = page.Cursor.OriginDone[class]
		}
		if done {
			return nil
		}
		var scan HeadScan
		if encoded != "" {
			if err := json.Unmarshal([]byte(encoded), &scan); err != nil {
				return err
			}
		} else {
			var err error
			if class < 0 {
				scan, err = s.lab.StartReservedScan()
			} else {
				key := stream
				if class >= 2 {
					key = "t"
				}
				scan, err = s.lab.StartHeadScan(class, key)
			}
			if err != nil {
				return err
			}
			if class >= 0 && stream == "h" && class < 2 && last != "" && !page.Cursor.OriginWrapped[class] {
				prefix := append(append(append([]byte("head/"), byte(class), 'h'), []byte(last)...), 0, 255)
				for i := range scan.After {
					scan.After[i] = append([]byte(nil), prefix...)
				}
			}
		}
		remaining := min(budget, min(limit-page.Inspected, wanted-len(page.Candidates)))
		// SelectHeadPass separately caps global visited heads at 128. Restrict
		// this pass further so multiple streams cannot multiply that budget.
		visited := 0
		headStarted := time.Now()
		selected, err := s.lab.SelectHeadPass(ctx, scan, remaining, func(origin string) bool {
			visited++
			if visited > limit-page.Inspected {
				return false
			}
			return admit(origin)
		}, limit-page.Inspected)
		s.measurePhase("native_select_heads", headStarted)
		if err != nil {
			return err
		}
		if predicateErr != nil {
			return predicateErr
		}
		if selected.Examined > limit-page.Inspected {
			return errors.New("global native scan visit budget exceeded")
		}
		page.Inspected += selected.Examined
		for _, head := range selected.Heads {
			var record CandidateRecord
			recordStarted := time.Now()
			err = s.lab.WithReadView(ctx, head.Owner, func(r Reader) error {
				row, err := LoadPending(ctx, r, head.Head.ID)
				if err != nil {
					return err
				}
				record, err = CandidateFromPending(row)
				return err
			})
			s.measurePhase("native_select_record", recordStarted)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			c := record.Candidate
			if err = s.policy.Check(c.Request.URI); errors.Is(err, protection.ErrBlocked) {
				page.PolicyDeferred++
				continue
			} else if err != nil {
				return err
			}
			if class < 0 && c.State != "reserved" || class >= 0 && c.State != "pending" {
				continue
			}
			if s.evidence != nil {
				trapStarted := time.Now()
				blocked, err := s.evidenceTrapExcluded(ctx, c.Request.URI)
				s.measurePhase("native_select_trap", trapStarted)
				if err != nil {
					return err
				}
				if blocked {
					page.Trapped = append(page.Trapped, c)
					continue
				}
			}
			if ready != nil {
				readyStarted := time.Now()
				allowed, err := ready(c.Request)
				s.measurePhase("native_select_ready", readyStarted)
				if err != nil {
					return err
				}
				if !allowed {
					page.HostDeferred++
					continue
				}
			}
			page.Candidates = append(page.Candidates, c)
		}
		raw, err := json.Marshal(selected.Next)
		if err != nil {
			return err
		}
		if class < 0 {
			page.Cursor.After[0] = string(raw)
			page.Cursor.Done[0] = selected.End
		} else {
			page.Cursor.OriginAfter[class] = string(raw)
			page.Cursor.OriginDone[class] = selected.End
			if selected.End && stream == "h" && class < 2 && last != "" && !page.Cursor.OriginWrapped[class] {
				page.Cursor.OriginWrapped[class] = true
				page.Cursor.OriginAfter[class] = ""
				page.Cursor.OriginDone[class] = false
			}
		}
		return nil
	}
	if err := read(-1, max(1, limit/4)); err != nil {
		return page, err
	}
	for _, class := range []int{2, 3, 0, 1} {
		if err := read(class, max(1, (limit-page.Inspected)/4)); err != nil {
			return page, err
		}
	}
	for _, class := range []int{0, 1, 2, 3} {
		if err := read(class, limit-page.Inspected); err != nil {
			return page, err
		}
	}
	page.Complete = page.Cursor.Done[0]
	for _, done := range page.Cursor.OriginDone {
		page.Complete = page.Complete && done
	}
	return page, nil
}

func (s *WorkerStore) Scores(cs []frontier.Candidate) (map[string]float64, error) {
	if s.evidence != nil {
		return s.evidence.Scores(cs)
	}
	return map[string]float64{}, nil
}

func (s *WorkerStore) Pending(ctx context.Context, after string, limit int) ([]frontier.Candidate, string, error) {
	if limit < 1 {
		return nil, after, errorsLimit
	}
	limit = min(limit, 128)
	var scan HeadScan
	var err error
	if after == "" {
		scan, err = s.lab.StartActiveScan()
	} else {
		err = json.Unmarshal([]byte(after), &scan)
	}
	if err != nil {
		return nil, after, err
	}
	if scan.Class != -2 || scan.Strategy != "a" {
		return nil, after, errors.New("invalid active export cursor")
	}
	page, err := s.lab.SelectHeadPass(ctx, scan, limit, func(string) bool { return true })
	if err != nil {
		return nil, after, err
	}
	var out []frontier.Candidate
	for _, head := range page.Heads {
		err = s.lab.WithReadView(ctx, head.Owner, func(r Reader) error {
			row, err := LoadPending(ctx, r, head.Head.ID)
			if err != nil {
				return err
			}
			record, err := CandidateFromPending(row)
			if err != nil {
				return err
			}
			if exportable(record) {
				out = append(out, record.Candidate)
			}
			return nil
		})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, after, err
		}
	}
	raw, err := json.Marshal(page.Next)
	if err != nil {
		return nil, after, err
	}
	return out, string(raw), nil
}
