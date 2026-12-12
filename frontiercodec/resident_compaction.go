package frontiercodec

// Cold projection is not scheduling: only explicitly touched URL identities are
// compacted. Revisions remain monotonic when a latest journal pointer is retired.
// Journal retirement still requires a completed active-state checkpoint; this
// helper deliberately cannot delete journal entries or restore an old baseline.
import (
	"context"
	"encoding/json"
	"errors"

	"github.com/iakinsey/delver/protection"
)

func residentStoredRevision(ctx context.Context, r Reader, id int64) (uint64, error) {
	raw, err := r.Get(ctx, residentColdVersionKey(id))
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, errors.New("invalid cold resident revision")
	}
	return readResidentSequence(raw), nil
}
func (l *Lab) CompactResidentRecord(ctx context.Context, owner Owner, id int64, policy *protection.Policy) (bool, error) {
	if id <= 0 || policy == nil {
		return false, errors.New("exact resident identity and protection required")
	}
	compacted := false
	err := l.WithOwner(owner, func(e Engine) error {
		raw, err := e.Get(ctx, residentLatestKey(id))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var pointer residentLatest
		if err = json.Unmarshal(raw, &pointer); err != nil {
			return err
		}
		current, err := LoadResidentCurrent(ctx, e, id, policy)
		if err != nil {
			return err
		}
		if current.Revision != pointer.Sequence {
			return errors.New("cold projection pointer differs from current request")
		}
		row, err := CandidatePending(current.Record)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			return err
		}
		refs := []string{row.URI, current.Record.Candidate.Request.Origin, current.Record.Candidate.Request.ScopeRoot}
		return policy.GuardMany(refs, func() error {
			err := e.Commit(ctx, []Mutation{{Record: Record{residentRecordKey(id), encoded}}, {Record: Record{residentColdVersionKey(id), number(current.Revision)}}, {Record: Record{Key: residentLatestKey(id)}, Delete: true}})
			if err == nil {
				compacted = true
			}
			return err
		})
	})
	return compacted, err
}
