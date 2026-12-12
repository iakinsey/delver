package originfrontier

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/types/message"
)

func nativeRetryFixture() frontier.RetryPolicy {
	return frontier.RetryPolicy{Share: .2, Limit: 4, Base: flow.Duration(time.Second), Maximum: flow.Duration(3 * time.Second), FailureThreshold: 3, HostCooldown: flow.Duration(time.Second), HostCooldownMax: flow.Duration(time.Minute), ProbeInterval: flow.Duration(time.Second)}
}
func TestNativeHTTPRetryPlanPreservesPathAndConfiguredDelays(t *testing.T) {
	w := Work{ID: 99, URL: "http://retry.test/", Origin: "http://retry.test", Site: "retry.test", Depth: 4, Hops: 2, Repeated: true, RepeatedExempt: true, Source: "http://source.test/", Scope: "http://retry.test/", RequestID: "old", MessageID: "old", QueueAttempts: 2}
	p := nativeRetryFixture()
	for attempt, delay := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second} {
		response := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w.URL, Attempt: attempt}, Timestamp: 100, ElapsedTimeMs: 125, Retryable: true, FailureClass: "timeout"}
		next, missing, err := planNativeHTTPRetry(w, response, p, false, time.Unix(100, 0).Add(950*time.Millisecond).UnixNano())
		if err != nil || missing || next == nil {
			t.Fatal(next, missing, err)
		}
		if next.ReadyAt != time.Unix(100, 0).Add(950*time.Millisecond+delay).UnixNano() || next.Depth != w.Depth || next.Hops != w.Hops || next.Repeated != w.Repeated || next.RepeatedExempt != w.RepeatedExempt || next.Source != w.Source || next.Scope != w.Scope || next.ID != 0 || next.RequestID != "" || next.MessageID != "" || next.QueueAttempts != 0 {
			t.Fatal(next)
		}
		var extra readyRequestMetadata
		if err = json.Unmarshal([]byte(next.Extra), &extra); err != nil || extra.Attempt != attempt+1 || extra.Generation != "" {
			t.Fatal(extra, err)
		}
	}
	response := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w.URL}, Timestamp: 100, Retryable: true, RetryAfterMS: 10000}
	next, _, err := planNativeHTTPRetry(w, response, p, false, time.Unix(100, 0).UnixNano())
	if err != nil || next.ReadyAt != time.Unix(110, 0).UnixNano() {
		t.Fatal("Retry-After lower bound changed", next, err)
	}
	response.RetryAfterMS = math.MaxInt64
	next, _, err = planNativeHTTPRetry(w, response, p, false, time.Unix(100, 0).UnixNano())
	if err != nil || next.ReadyAt != math.MaxInt64 {
		t.Fatal("Retry-After overflowed into immediate work", next, err)
	}
}
func TestNativeHTTPRetryPlanExclusionExhaustionAndUnavailableClock(t *testing.T) {
	w := Work{URL: "http://retry.test/", Origin: "http://retry.test", Site: "retry.test"}
	p := nativeRetryFixture()
	for _, class := range []string{"excluded", "policy", "cancelled"} {
		r := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w.URL}, Timestamp: 100, Retryable: true, FailureClass: class}
		if next, _, err := planNativeHTTPRetry(w, r, p, false, time.Unix(100, 0).UnixNano()); err != nil || next != nil {
			t.Fatal(class, next, err)
		}
	}
	r := message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: w.URL, Attempt: p.Limit}, Timestamp: 100, Retryable: true}
	if next, _, err := planNativeHTTPRetry(w, r, p, false, time.Unix(100, 0).UnixNano()); err != nil || next != nil {
		t.Fatal(next, err)
	}
	r.Attempt = 0
	if next, _, err := planNativeHTTPRetry(w, r, p, true, time.Unix(100, 0).UnixNano()); err != nil || next != nil {
		t.Fatal(next, err)
	}
	r.Timestamp = 0
	if next, missing, err := planNativeHTTPRetry(w, r, p, false, time.Unix(100, 0).UnixNano()); err != nil || missing || next == nil || next.ReadyAt != time.Unix(101, 0).UnixNano() {
		t.Fatal("response clock was used in place of output observation", next, missing, err)
	}
	if next, missing, err := planNativeHTTPRetry(w, r, p, false, 0); err != nil || !missing || next != nil {
		t.Fatal("missing owner observation invented", next, missing, err)
	}
	r.Timestamp = 100
	r.URI = "http://different.test/"
	if _, _, err := planNativeHTTPRetry(w, r, p, false, time.Unix(100, 0).UnixNano()); err == nil {
		t.Fatal("foreign outcome accepted")
	}
}
