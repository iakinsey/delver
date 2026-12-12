package frontiermodel

import (
	"reflect"
	"testing"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestAdmissionPlanPreservesRetryAndBetterPathLifecycle(t *testing.T) {
	existing := Candidate{State: "retry_wait", Sequence: 19, NextAttempt: 12345, LastFailure: "timeout", Request: message.FetcherRequest{URI: "https://site.test/page", RequestID: "original", FrontierGeneration: "original", Depth: 8, Hops: 3, Attempt: 2}}
	incoming := message.FetcherRequest{URI: existing.Request.URI, Depth: 2, Hops: 1, Origin: "https://source.test/", ScopeRoot: "https://root.test/"}
	decision, err := PlanAdmission(&existing, incoming, "policy", 0, 100, nil)
	if err != nil || decision.Reschedule || decision.NeedsSlot || decision.Candidate.NextAttempt != existing.NextAttempt || decision.Candidate.Request.Attempt != 2 || decision.Candidate.Request.RequestID != "original" || decision.Candidate.Request.ScopeRoot != incoming.ScopeRoot {
		t.Fatal(decision, err)
	}
	existing.State = "reserved"
	decision, err = PlanAdmission(&existing, incoming, "policy", 0, 100, nil)
	if err != nil || !decision.RemoveReservation || !decision.Reschedule || decision.NeedsSlot || decision.Candidate.Sequence != 19 || decision.Candidate.Request.RequestID != "original" {
		t.Fatal(decision, err)
	}
}
func TestAdmissionPlanDoesNotReopenRetainedFailuresOrSamePolicyExclusions(t *testing.T) {
	for _, state := range []string{"failed", "dedup", "excluded"} {
		c := Candidate{State: state, Terminal: 90, ExclusionPolicy: "same", Request: message.FetcherRequest{URI: "https://site.test/", Depth: 10, Hops: 3}}
		decision, err := PlanAdmission(&c, message.FetcherRequest{URI: c.Request.URI}, "same", 0, 100, func() types.UUID { t.Fatal("allocated identity for unchanged state"); return "" })
		if err != nil || decision.NeedsSlot || decision.Reschedule || !reflect.DeepEqual(c, decision.Candidate) {
			t.Fatal(state, decision, err)
		}
	}
}
func TestAdmissionPlanAllocatesNewGenerationOnlyForNewOrReopenedExclusion(t *testing.T) {
	id := func() types.UUID { return "allocated" }
	request := message.FetcherRequest{URI: "https://site.test/", Depth: 2, Hops: 1}
	fresh, err := PlanAdmission(nil, request, "policy", 21, 100, id)
	if err != nil || fresh.Candidate.Request.FrontierGeneration != "allocated" || fresh.Candidate.Sequence != 21 || !fresh.NewRecord || !fresh.NeedsSlot {
		t.Fatal(fresh, err)
	}
	old := Candidate{State: "excluded", Sequence: 8, Terminal: 90, ExclusionPolicy: "old", LastFailure: "excluded", NextAttempt: 456, Request: message.FetcherRequest{URI: request.URI, Host: "site.test", RequestID: "old", FrontierGeneration: "old", Attempt: 3}}
	reopened, err := PlanAdmission(&old, request, "new", 0, 100, id)
	if err != nil || reopened.NewRecord || !reopened.NeedsSlot || !reopened.Reschedule || reopened.Candidate.ExclusionPolicy != "" || reopened.Candidate.Request.Attempt != 0 || reopened.Candidate.Sequence != 8 || reopened.Candidate.Request.FrontierGeneration != "allocated" {
		t.Fatal(reopened, err)
	}
}
