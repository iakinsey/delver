package frontiercodec

// Request owners retain compact active identity/lifecycle descriptors. Full
// payload materialization follows resident identity selection, outside the actor.
// Cold storage never decides runnable order or resolves an unknown active URL.
import (
	"context"
	"errors"
	"unsafe"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func OpenResidentRequestOwner(ctx context.Context, engine Engine, source string, initial []ResidentChange, budget int64, policy *protection.Policy, pools ...*ResidentMemory) (*ResidentShard, error) {
	return openResidentShard(ctx, engine, source, initial, budget, policy, true, pools...)
}

func residentHasActiveRequest(change ResidentChange) bool {
	switch change.State {
	case "pending":
		return change.Row.Queued
	case "reserved", "dispatched", "retry_wait":
		return true
	default:
		return false
	}
}

// residentRequestState is the authoritative active lifecycle descriptor.
// Full request payloads live in the durable event/cold record, not in every
// pending slot. Only an already selected identity is materialized.
type residentRequestState struct {
	ID         int64
	URI, Site  string
	Sequence   int64
	Revision   uint64
	Exportable bool
	State      uint8
}

func residentRequestBytes(current residentRequestState) int64 {
	return int64(unsafe.Sizeof(current)) + 48 + int64(len(current.URI))
}
func requestState(current ResidentCurrent) residentRequestState {
	var state uint8
	switch current.Record.Candidate.State {
	case "pending":
		state = 1
	case "reserved":
		state = 2
	case "dispatched":
		state = 3
	case "retry_wait":
		state = 4
	}
	return residentRequestState{ID: current.Record.ID, URI: current.Record.Candidate.Request.URI,
		Site: site.Key(current.Record.Candidate.Request.URI), Sequence: current.Record.Candidate.Sequence,
		Revision: current.Revision, Exportable: exportable(current.Record), State: state}
}
func (c residentRequestState) key() residentPendingKey { return residentPendingKey{c.Sequence, c.ID} }
func cloneResidentCurrent(current ResidentCurrent) ResidentCurrent {
	current.Record.Candidate.Origins = append([]int64(nil), current.Record.Candidate.Origins...)
	return current
}
func (s *residentState) insertRequest(current ResidentCurrent) error {
	return s.insertRequestState(requestState(current))
}
func (s *residentState) insertRequestState(current residentRequestState) error {
	if old, ok := s.requestIDs[current.URI]; ok && old != current.ID {
		return errors.New("resident request URL has conflicting active identities")
	}
	key := current.Site
	if err := s.ensureReward(key, nil); err != nil {
		return err
	}
	charge := residentRequestBytes(current)
	if !s.takeMemory(charge) {
		return errors.New("resident request working memory exhausted")
	}
	entry := s.siteRewards[key]
	entry.references++
	s.siteRewards[key] = entry
	current.Site = entry.key
	s.requests[current.ID] = current
	if current.Exportable {
		s.pendingIDs.ReplaceOrInsert(current.key(), current.ID)
	}
	s.requestIDs[current.URI] = current.ID
	s.bytes += charge
	return nil
}

func (r *ResidentShard) Current(ctx context.Context, id int64) (ResidentCurrent, error) {
	if !r.requestOwner || id <= 0 {
		return ResidentCurrent{}, errors.New("complete resident request owner and positive identity required")
	}
	return r.currentRequest(ctx, residentQuery{requestID: id, done: make(chan residentAnswer, 1)}, false)
}

// CurrentRequest resolves active identity in the resident exact directory, then
// materializes that stable ID. Unknown URLs never trigger a cold lookup.
func (r *ResidentShard) CurrentRequest(ctx context.Context, uri string) (ResidentCurrent, error) {
	canonical, err := frontiermodel.Normalize(uri, "")
	if err != nil || !r.requestOwner {
		return ResidentCurrent{}, errors.New("complete request owner and valid URL required")
	}
	return r.currentRequest(ctx, residentQuery{requestURI: canonical, done: make(chan residentAnswer, 1)}, false)
}

// CurrentRequestSettled waits only for an already active transition affecting
// this exact URL. Publication acknowledgments must observe fast completion
// after its commit, without polling or falsely acknowledging a reservation.
func (r *ResidentShard) CurrentRequestSettled(ctx context.Context, uri string) (ResidentCurrent, error) {
	canonical, err := frontiermodel.Normalize(uri, "")
	if err != nil || !r.requestOwner {
		return ResidentCurrent{}, errors.New("complete request owner and valid URL required")
	}
	return r.currentRequest(ctx, residentQuery{requestURI: canonical, done: make(chan residentAnswer, 1)}, true)
}

// activeIdentity resolves only the owner's active directory. Callers that need
// a URL reference must not hydrate a complete request merely to obtain its ID.
func (r *ResidentShard) activeIdentity(ctx context.Context, uri string) (residentRequestState, error) {
	if !r.requestOwner {
		return residentRequestState{}, errors.New("resident request owner required")
	}
	return r.activeState(ctx, residentQuery{requestURI: uri, done: make(chan residentAnswer, 1)}, true)
}
func (r *ResidentShard) activeState(ctx context.Context, q residentQuery, settle bool) (residentRequestState, error) {
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return residentRequestState{}, err
	}
	for {
		answer, err := r.answerResident(ctx, q)
		if settle && errors.Is(err, ErrReadChanged) && answer.changed != nil {
			select {
			case <-answer.changed:
				continue
			case <-ctx.Done():
				return residentRequestState{}, ctx.Err()
			}
		}
		if err != nil {
			return residentRequestState{}, err
		}
		if answer.request == nil {
			return residentRequestState{}, errors.New("resident request reply lacks state")
		}
		if err := r.policy.Check(answer.request.URI); err != nil {
			return residentRequestState{}, err
		}
		return *answer.request, nil
	}
}
func (r *ResidentShard) currentRequest(ctx context.Context, q residentQuery, settle bool) (ResidentCurrent, error) {
	for {
		selected, err := r.activeState(ctx, q, settle)
		if err != nil {
			return ResidentCurrent{}, err
		}
		current, err := r.materializeRequest(ctx, selected)
		if settle && (errors.Is(err, ErrReadChanged) || errors.Is(err, ErrNotFound)) {
			if err := ctx.Err(); err != nil {
				return ResidentCurrent{}, err
			}
			continue
		}
		return current, err
	}
}

func (r *ResidentShard) activeCounts(ctx context.Context) (map[string]int64, uint64, error) {
	if !r.requestOwner {
		return nil, 0, errors.New("request owner required")
	}
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return nil, 0, err
	}
	answer, err := r.answerResident(ctx, residentQuery{startupCounts: true, done: make(chan residentAnswer, 1)})
	return answer.sites, answer.maxSequence, err
}

// materializeRequest performs bounded point reads only after the resident owner
// selected an identity. It never runs on the actor loop or scans a schedule.
func (r *ResidentShard) materializeRequest(ctx context.Context, selected residentRequestState) (ResidentCurrent, error) {
	if err := r.policy.Check(selected.URI); err != nil {
		return ResidentCurrent{}, err
	}
	provider, ok := r.ownerEngine.(Snapshotter)
	if !ok {
		return ResidentCurrent{}, errors.New("resident payload materialization requires a committed snapshot")
	}
	view, err := provider.ReadView(ctx)
	if err != nil {
		return ResidentCurrent{}, err
	}
	current, err := LoadResidentCurrent(ctx, view, selected.ID, r.policy)
	closeErr := view.Close()
	if err != nil {
		return ResidentCurrent{}, err
	}
	if closeErr != nil {
		return ResidentCurrent{}, closeErr
	}
	if requestState(current) != selected {
		return ResidentCurrent{}, ErrReadChanged
	}
	answer, err := r.answerResident(ctx, residentQuery{requestID: selected.ID, done: make(chan residentAnswer, 1)})
	if err != nil {
		return ResidentCurrent{}, err
	}
	if answer.request == nil || *answer.request != selected {
		return ResidentCurrent{}, ErrReadChanged
	}
	if err := r.policy.Check(selected.URI); err != nil {
		return ResidentCurrent{}, err
	}
	for _, source := range []*string{&current.Record.Candidate.Request.Origin, &current.Record.Candidate.Request.ScopeRoot} {
		if *source == "" {
			continue
		}
		if err := r.policy.Check(*source); errors.Is(err, protection.ErrBlocked) {
			*source = ""
		} else if err != nil {
			return ResidentCurrent{}, err
		}
	}
	return current, nil
}
