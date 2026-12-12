package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
)

type residentSiteReward struct {
	key        string
	references int
	reward     residentReward
}

func residentRewardBytes(key string, reward residentReward) int64 {
	return int64(144 + len(key) + len(reward.LastHash))
}
func (s *residentState) ensureReward(key string, reward *residentReward) error {
	old, ok := s.siteRewards[key]
	if !ok {
		old.key = key
	}
	next := old.reward
	if reward != nil && (!ok || reward.Revision >= next.Revision) {
		next = *reward
	}
	charge := residentRewardBytes(key, next)
	if ok {
		charge -= residentRewardBytes(key, old.reward)
	}
	if charge > 0 && !s.takeMemory(charge) {
		return errors.New("resident reward memory exhausted")
	}
	s.bytes += charge
	if charge < 0 {
		s.releaseMemory(-charge)
	}
	old.reward = next
	s.siteRewards[key] = old
	return nil
}
func (s *residentState) releaseInactiveRewards(changes []ResidentChange) {
	for _, c := range changes {
		key := c.Row.Site
		entry, ok := s.siteRewards[key]
		if ok && entry.references == 0 {
			charge := residentRewardBytes(key, entry.reward)
			delete(s.siteRewards, key)
			s.bytes -= charge
			s.releaseMemory(charge)
		}
	}
}
func (r *ResidentShard) residentReward(ctx context.Context, key string, update *residentReward) (residentReward, error) {
	if !r.requestOwner {
		return residentReward{}, errors.New("complete request owner required")
	}
	if err := validateResidentOwner(r.ownerEngine); err != nil {
		return residentReward{}, err
	}
	if update != nil && (math.IsNaN(update.Value) || math.IsInf(update.Value, 0)) {
		return residentReward{}, errors.New("nonfinite reward")
	}
	var answer residentAnswer
	var err error
	for {
		answer, err = r.answerResident(ctx, residentQuery{rewardSite: key, rewardUpdate: update, done: make(chan residentAnswer, 1)})
		if update == nil || !errors.Is(err, ErrReadChanged) || answer.changed == nil {
			break
		}
		select {
		case <-answer.changed:
		case <-ctx.Done():
			return residentReward{}, ctx.Err()
		}
	}
	if err != nil {
		return residentReward{}, err
	}
	if answer.reward == nil {
		return residentReward{}, ErrNotFound
	}
	return *answer.reward, nil
}
func readResidentReward(ctx context.Context, r Reader, key string) (residentReward, error) {
	raw, err := r.Get(ctx, []byte("site_reward/"+key))
	if errors.Is(err, ErrNotFound) {
		return residentReward{}, nil
	}
	if err != nil {
		return residentReward{}, err
	}
	var reward residentReward
	err = json.Unmarshal(raw, &reward)
	if err == nil && (math.IsNaN(reward.Value) || math.IsInf(reward.Value, 0)) {
		err = errors.New("nonfinite persisted reward")
	}
	return reward, err
}
func (s *ResidentFrontier) refreshResidentReward(ctx context.Context, owner Owner, key string) error {
	reward, err := readResidentReward(ctx, s.engines[owner.Shard], key)
	if err != nil {
		return err
	}
	_, err = s.actors[owner.Shard].residentReward(ctx, key, &reward)
	// A terminal site's final request may already have left active memory. A
	// later discovery loads its cold reward once on activation, never in selection.
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
func (s *ResidentFrontier) Scores(candidates []frontier.Candidate) (map[string]float64, error) {
	if len(candidates) > 128 {
		return nil, errorsLimit
	}
	if err := s.healthError(); err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, c := range candidates {
		if _, ok := out[c.Request.Host]; ok {
			continue
		}
		_, actor, err := s.owner(c.Request.URI)
		if err != nil {
			return nil, err
		}
		reward, err := actor.residentReward(context.Background(), site.Key(c.Request.URI), nil)
		if errors.Is(err, ErrNotFound) {
			out[c.Request.Host] = 0
			continue
		}
		if err != nil {
			return nil, err
		}
		out[c.Request.Host] = reward.Value
	}
	return out, nil
}

var _ frontier.FrontierStore = (*ResidentFrontier)(nil)
