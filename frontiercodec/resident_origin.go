package frontiercodec

import (
	"container/heap"
	"context"
	"errors"
	"net/url"
)

// Origin transitions are owned by the same actor as the site's URL lifecycle.
// HTTP gates remain authoritative. This state preserves frontier pacing and
// retry cooldowns without querying stored URL prefixes or historical records.
type ResidentOriginChange struct {
	Origin, Site         string
	PaceUntil, CoolUntil int64
	Failures             int
	ExpectedRevision     uint64
}
type ResidentOriginStatus struct {
	ResidentOriginChange
	Revision uint64
}

func (s ResidentOriginStatus) Until() int64 { return max(s.PaceUntil, s.CoolUntil) }

type residentOriginDeadline struct {
	origin   string
	until    int64
	position int
}
type residentOriginDeadlines []*residentOriginDeadline

func (h residentOriginDeadlines) Len() int { return len(h) }
func (h residentOriginDeadlines) Less(i, j int) bool {
	if h[i].until != h[j].until {
		return h[i].until < h[j].until
	}
	return h[i].origin < h[j].origin
}
func (h residentOriginDeadlines) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].position = i
	h[j].position = j
}
func (h *residentOriginDeadlines) Push(v interface{}) {
	d := v.(*residentOriginDeadline)
	d.position = len(*h)
	*h = append(*h, d)
}
func (h *residentOriginDeadlines) Pop() interface{} {
	n := len(*h) - 1
	d := (*h)[n]
	(*h)[n] = nil
	*h = (*h)[:n]
	d.position = -1
	return d
}
func originStatusBytes(s ResidentOriginChange) int64 { return int64(256 + len(s.Origin) + len(s.Site)) }
func (s *residentState) applyOrigin(change *ResidentOriginChange) error {
	if change == nil {
		return nil
	}
	if _, ok := s.originStatus[change.Origin]; !ok {
		charge := originStatusBytes(*change)
		if !s.takeMemory(charge) {
			return errors.New("resident origin memory exhausted")
		}
		s.bytes += charge
	}
	s.originStatus[change.Origin] = ResidentOriginStatus{ResidentOriginChange: *change, Revision: change.ExpectedRevision}
	if d := s.originDeadlines[change.Origin]; d != nil {
		heap.Remove(&s.originDue, d.position)
		delete(s.originDeadlines, change.Origin)
	}
	until := max(change.PaceUntil, change.CoolUntil)
	if until > 0 {
		d := &residentOriginDeadline{origin: change.Origin, until: until}
		s.originDeadlines[change.Origin] = d
		heap.Push(&s.originDue, d)
	}
	s.wakeOrigin(change.Origin)
	return nil
}
func (s *residentState) wakeOrigin(origin string) {
	for class := 0; class < 4; class++ {
		for strategy := 0; strategy < 4; strategy++ {
			o := s.parked[class][strategy][origin]
			if o == nil {
				continue
			}
			delete(s.parked[class][strategy], origin)
			o.parked[strategy] = false
			if s.origins[originClass(origin, class)] == o && o.queues[strategy].Len() > 0 && o.position[strategy] < 0 {
				heap.Push(&s.heads[class][strategy], o)
				if strategy == 2 {
					s.rememberSiteHead(o)
				}
			}
		}
	}
}
func (s *residentState) wakeDueOrigins(now int64) {
	for n := 0; n < 128 && len(s.originDue) > 0; n++ {
		next := s.originDue[0]
		if next.until > now {
			return
		}
		heap.Pop(&s.originDue)
		delete(s.originDeadlines, next.origin)
		s.wakeOrigin(next.origin)
	}
}
func validateResidentOrigin(change ResidentChange) error {
	o := change.Origin
	if o == nil {
		return nil
	}
	u, err := url.Parse(o.Origin)
	if err != nil || u.Scheme+"://"+u.Host != o.Origin || o.Origin != change.Row.Origin || o.Site != change.Row.Site || o.Failures < 0 || o.PaceUntil < 0 || o.CoolUntil < 0 {
		return errors.New("invalid resident origin transition")
	}
	return nil
}
func (r *ResidentShard) OriginStatus(ctx context.Context, origin string) (ResidentOriginStatus, error) {
	return r.originStatus(ctx, origin, false)
}

func (r *ResidentShard) OriginStatusSettled(ctx context.Context, origin string) (ResidentOriginStatus, error) {
	return r.originStatus(ctx, origin, true)
}

func (r *ResidentShard) originStatus(ctx context.Context, origin string, settle bool) (ResidentOriginStatus, error) {
	if !r.requestOwner {
		return ResidentOriginStatus{}, errors.New("full request owner required")
	}
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return ResidentOriginStatus{}, err
	}
	if err := r.policy.CheckOrigin(origin + "/"); err != nil {
		return ResidentOriginStatus{}, err
	}
	var answer residentAnswer
	var err error
	for {
		answer, err = r.answerResident(ctx, residentQuery{origin: origin, done: make(chan residentAnswer, 1)})
		if !settle || !errors.Is(err, ErrReadChanged) || answer.changed == nil {
			break
		}
		select {
		case <-answer.changed:
		case <-ctx.Done():
			return ResidentOriginStatus{}, ctx.Err()
		}
	}
	if err != nil {
		return ResidentOriginStatus{}, err
	}
	if answer.origin == nil {
		return ResidentOriginStatus{}, errors.New("origin reply lacks state")
	}
	return *answer.origin, nil
}
