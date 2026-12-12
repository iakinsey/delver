package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"sort"

	"github.com/RaduBerinde/btreemap"
	"github.com/iakinsey/delver/frontier"
)

type residentPendingKey struct{ Sequence, ID int64 }

func compareResidentPending(a, b residentPendingKey) int {
	if a.Sequence < b.Sequence {
		return -1
	}
	if a.Sequence > b.Sequence {
		return 1
	}
	if a.ID < b.ID {
		return -1
	}
	if a.ID > b.ID {
		return 1
	}
	return 0
}
func newResidentPendingDirectory() *btreemap.BTreeMap[residentPendingKey, int64] {
	return btreemap.New[residentPendingKey, int64](16, compareResidentPending)
}
func pendingKey(current ResidentCurrent) residentPendingKey {
	return residentPendingKey{current.Record.Candidate.Sequence, current.Record.ID}
}
func (r *ResidentShard) pendingRecords(ctx context.Context, after residentPendingKey, limit int) ([]ResidentCurrent, error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return nil, err
	}
	answer, err := r.answerResident(ctx, residentQuery{exportPending: true, exportAfter: after, limit: limit, done: make(chan residentAnswer, 1)})
	if err != nil {
		return nil, err
	}
	var records []ResidentCurrent
	for _, selected := range answer.requests {
		current, err := r.materializeRequest(ctx, selected)
		if err != nil {
			return nil, err
		}
		records = append(records, current)
	}
	return records, nil
}
func (s *residentState) pendingRecords(after residentPendingKey, limit int) []residentRequestState {
	var records []residentRequestState
	s.pendingIDs.AscendFunc(btreemap.GT(after), btreemap.Max[residentPendingKey](), func(_ residentPendingKey, id int64) bool {
		current, ok := s.requests[id]
		if ok {
			records = append(records, current)
		}
		return len(records) < limit
	})
	return records
}
func (s *ResidentFrontier) Pending(ctx context.Context, after string, limit int) ([]frontier.Candidate, string, error) {
	if limit < 1 {
		return nil, after, errorsLimit
	}
	limit = min(128, limit)
	cursor := struct {
		Version int
		Source  string
		After   residentPendingKey
	}{Version: 1, Source: s.manifest.SourceSHA256}
	if after != "" {
		if err := json.Unmarshal([]byte(after), &cursor); err != nil {
			return nil, after, err
		}
	}
	if cursor.Version != 1 || cursor.Source != s.manifest.SourceSHA256 || cursor.After.Sequence < 0 || cursor.After.ID < 0 {
		return nil, after, errors.New("pending cursor belongs to another frontier")
	}
	var merged []ResidentCurrent
	for _, actor := range s.actors {
		rows, err := actor.pendingRecords(ctx, cursor.After, limit)
		if err != nil {
			return nil, after, err
		}
		merged = append(merged, rows...)
	}
	sort.Slice(merged, func(i, j int) bool { return compareResidentPending(pendingKey(merged[i]), pendingKey(merged[j])) < 0 })
	var out []frontier.Candidate
	for _, current := range merged[:min(limit, len(merged))] {
		if err := ctx.Err(); err != nil {
			return out, after, err
		}
		cursor.After = pendingKey(current)
		if err := s.policy.Check(current.Record.Candidate.Request.URI); err != nil {
			return out, after, err
		}
		out = append(out, current.Record.Candidate)
	}
	raw, err := json.Marshal(cursor)
	return out, string(raw), err
}
