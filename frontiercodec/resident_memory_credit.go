package frontiercodec

// The owner retains detached records' charges while I/O is in flight. New state
// consumes prepaid credits; releasing old state and racing another shard for the
// same budget is never part of commit/rollback. No allocator lock spans I/O.
func (s *residentState) takeMemory(n int64) bool {
	if s.credit >= n {
		s.credit -= n
		return true
	}
	extra := n - s.credit
	if !s.memory.take(extra) {
		return false
	}
	s.credit = 0
	return true
}
func (s *residentState) releaseMemory(n int64) {
	if !s.holding {
		s.memory.release(n)
	}
}
func (s *residentState) releaseCredit() { s.memory.release(s.credit); s.credit = 0 }
func (s *residentState) changeCharge(changes []ResidentChange) int64 {
	var total int64
	origins := map[string]bool{}
	statusOrigins := map[string]bool{}
	rewardSites := map[string]bool{}
	for _, c := range changes {
		if c.Origin != nil && !statusOrigins[c.Origin.Origin] {
			if _, ok := s.originStatus[c.Origin.Origin]; !ok {
				total += originStatusBytes(*c.Origin)
			}
			statusOrigins[c.Origin.Origin] = true
		}
		if s.requests != nil && residentHasActiveRequest(c) {
			if !rewardSites[c.Row.Site] {
				rewardSites[c.Row.Site] = true
				old, ok := s.siteRewards[c.Row.Site]
				next := old.reward
				if c.SiteReward != nil && c.SiteReward.Revision >= next.Revision {
					next = *c.SiteReward
				}
				charge := residentRewardBytes(c.Row.Site, next)
				if ok {
					charge -= residentRewardBytes(c.Row.Site, old.reward)
				}
				if charge > 0 {
					total += charge
				}
			}
			current := ResidentCurrent{Record: CandidateRecord{ID: c.Row.ID, Candidate: *c.Candidate}}
			current.Record.Candidate.Request.URI = c.Row.URI
			total += residentRequestBytes(requestState(current))
		}
		if c.State == "reserved" || c.State == "retry_wait" {
			total += int64(128 + len(c.Row.Origin) + len(c.Row.Site))
			continue
		}
		if c.State != "pending" || !c.Row.Queued {
			continue
		}
		order, err := makeResidentSlotOrder(c)
		if err != nil {
			// The write path validates events before reserving memory. Keep
			// invalid input unaffordable if that invariant is ever violated.
			return s.memory.Capacity() + 1
		}
		total += slotBytes(&residentSlot{order: order})
		key := originClass(c.Row.Origin, c.Row.Class)
		if s.origins[key] == nil && !origins[key] {
			total += int64(512 + 2*len(c.Row.Origin) + 2*len(c.Row.Site))
			origins[key] = true
		}
	}
	return total
}
func (s *residentState) restoreHeld(slots []*residentSlot, recovery []*residentRecovery, requests []residentRequestState) error {
	for _, current := range requests {
		if err := s.insertRequestState(current); err != nil {
			return err
		}
	}
	for _, r := range recovery {
		if err := s.insertRecovery(r); err != nil {
			return err
		}
	}
	for _, r := range slots {
		if err := s.insert(r); err != nil {
			return err
		}
	}
	return nil
}
