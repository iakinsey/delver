package frontiermodel

import (
	"fmt"
	"net/url"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// AdmissionDecision separates the retained URL-state rules from storage and
// scheduling. Protection, classification, capacity/lifetime tickets and commit
// fencing remain the caller's responsibilities. No sequence is allocated here.
type AdmissionDecision struct {
	Candidate                                           Candidate
	NewRecord, NeedsSlot, Reschedule, RemoveReservation bool
}

// PlanAdmission retains the current admission rules, including retry deadlines,
// better paths and exclusion-policy reopening. classified is a caller-owned
// candidate after source-priority classification; nil means no retained record.
func PlanAdmission(classified *Candidate, incoming message.FetcherRequest, exclusionPolicy string, sequence, now int64, newID func() types.UUID) (AdmissionDecision, error) {
	uri, err := Normalize(incoming.URI, "")
	if err != nil || incoming.Depth < 0 || incoming.Hops < 0 {
		return AdmissionDecision{}, fmt.Errorf("invalid admission URL or traversal metadata")
	}
	incoming.URI = uri
	if classified != nil {
		c := *classified
		c.Origins = append([]int64(nil), classified.Origins...)
		if c.Request.URI != uri {
			return AdmissionDecision{}, fmt.Errorf("admission identity differs from retained URL")
		}
		decision := AdmissionDecision{Candidate: c}
		if CoalescibleDiscovery(c, incoming, exclusionPolicy) {
			return decision, nil
		}
		if c.State == "retry_wait" {
			c.Request.Depth, c.Request.Hops, c.Request.ScopeRoot, c.Request.Origin = incoming.Depth, incoming.Hops, incoming.ScopeRoot, incoming.Origin
			decision.Candidate = c
			return decision, nil
		}
		decision.NeedsSlot = c.Terminal != 0
		decision.RemoveReservation = c.State == "reserved"
		decision.Reschedule = true
		if c.State == "excluded" {
			if newID == nil {
				return AdmissionDecision{}, fmt.Errorf("reopened exclusion requires request identity")
			}
			host := c.Request.Host
			c.Request = incoming
			c.Request.Host = host
			c.Request.Protocol = types.ProtocolHTTP
			c.Request.RequestID = newID()
			c.Request.FrontierGeneration = c.Request.RequestID
			c.Request.Attempt = 0
			c.ExclusionPolicy = ""
			c.LastFailure = ""
			c.NextAttempt = 0
			c.Discovered = now
		}
		c.Request.Depth, c.Request.Hops = incoming.Depth, incoming.Hops
		c.Terminal = 0
		c.State = "pending"
		decision.Candidate = c
		return decision, nil
	}
	if sequence < 1 {
		return AdmissionDecision{}, fmt.Errorf("new admission requires allocated traversal sequence")
	}
	parsed, _ := url.Parse(uri)
	if incoming.RequestID == "" {
		if newID == nil {
			return AdmissionDecision{}, fmt.Errorf("new admission requires request identity")
		}
		incoming.RequestID = newID()
	}
	incoming.FrontierGeneration = incoming.RequestID
	incoming.Host = parsed.Host
	incoming.Protocol = types.ProtocolHTTP
	return AdmissionDecision{Candidate: Candidate{Request: incoming, State: "pending", Sequence: sequence, Discovered: now}, NewRecord: true, NeedsSlot: true, Reschedule: true}, nil
}
