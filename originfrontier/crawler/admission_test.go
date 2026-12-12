package crawler

import (
	"context"
	"testing"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestAdmissionKeepsWireMessageAndEnforcesHostnameRestriction(t *testing.T) {
	s := testService(t)
	a := &Admission{Service: s, AllowedHostSuffixes: []string{"allowed.test"}}
	for _, uri := range []string{"https://elsewhere.test/new", "https://sub.allowed.test/new"} {
		m, err := types.NewMessage(message.FetcherRequest{URI: uri}, types.FetcherRequestType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = a.OnMessageContext(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 3 {
		t.Fatal(counts, err)
	}
}

func TestAdmissionMalformedMessageCannotMutateFrontier(t *testing.T) {
	s := testService(t)
	a := &Admission{Service: s}
	if _, err := a.OnMessageContext(context.Background(), types.Message{Message: []byte("{")}); err == nil {
		t.Fatal("expected parse error")
	}
	counts, err := s.Counts()
	if err != nil || counts["pending_and_active"] != 2 {
		t.Fatal(counts, err)
	}
}

type admissionRecorder struct {
	DiscoveryTarget
	requests []message.FetcherRequest
	explicit []bool
}

func (r *admissionRecorder) Discover(_ context.Context, requests []message.FetcherRequest, explicit bool) (int, error) {
	r.requests = append(r.requests, requests...)
	r.explicit = append(r.explicit, explicit)
	return len(requests), nil
}

func TestAdmissionRecoveryPreservesTraversalAndDeliveryMetadata(t *testing.T) {
	r := &admissionRecorder{DiscoveryTarget: testService(t)}
	a := &Admission{Service: r}
	request := message.FetcherRequest{URI: "https://allowed.test/recovery", Origin: "https://source.test/", Depth: 7, Hops: 3, Attempt: 2, RequestID: "delivery", FrontierGeneration: "generation", QueuedAt: 42}
	m, err := types.NewMessage(request, types.FetcherRequestType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.OnMessageContext(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if len(r.requests) != 1 {
		t.Fatal(r.requests)
	}
	request.ScopeRoot = request.URI
	if r.requests[0] != request {
		t.Fatalf("recovered delivery changed: got %+v want %+v", r.requests[0], request)
	}
}

func TestAdmissionRecoveryDoesNotGrantExplicitSeedPriority(t *testing.T) {
	r := &admissionRecorder{DiscoveryTarget: testService(t)}
	a := &Admission{Service: r, Recovery: true}
	m, e := types.NewMessage(message.FetcherRequest{URI: "https://recovered.test/"}, types.FetcherRequestType)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.OnMessageContext(context.Background(), m); e != nil {
		t.Fatal(e)
	}
	if len(r.explicit) != 1 || r.explicit[0] {
		t.Fatal("recovery acquired seed priority", r.explicit)
	}
}
