package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeOriginCooldownProbeSiblingAndRecoveryPersist(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	path := filepath.Join(root, "native")
	s, err := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	settings := nativeRetryFixture()
	settings.Limit = 0
	settings.FailureThreshold = 1
	settings.HostCooldown = 2 * settings.HostCooldown
	settings.HostCooldownMax = 8 * settings.HostCooldown
	if err = s.ConfigureHTTPRetries(ctx, settings); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UnixNano()
	var clock atomic.Int64
	clock.Store(base)
	s.clockNow = func() time.Time { return time.Unix(0, clock.Load()) }
	a := Work{URL: "http://same.test/a", Origin: "http://same.test", Site: "same.test"}
	sibling := Work{URL: "https://same.test/b", Origin: "https://same.test", Site: "same.test"}
	pages, err := s.Append(ctx, "input", []Work{a, sibling})
	if err != nil {
		t.Fatal(err)
	}
	failure, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: a.URL, RequestID: "failure"}, Retryable: true, FailureClass: "timeout", Error: "synthetic timeout"}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(pages[0].Sequence), 0, "delivery", []types.Message{failure}); err != nil {
		t.Fatal(err)
	}
	aHead, found := s.Head(a.Origin, BreadthFirst)
	if found || aHead.ReadyAt != base+settings.HostCooldown.Value().Nanoseconds() {
		t.Fatal(aHead, found)
	}
	bHead, found := s.Head(sibling.Origin, BreadthFirst)
	if !found || bHead.ReadyAt != 0 {
		t.Fatal("cooldown hid a ready sibling origin", bHead, found)
	}
	if allowed, e := s.ClaimOriginProbe(ctx, a); e != nil || allowed {
		t.Fatal("probe bypassed initial cooldown", allowed, e)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	s.clockNow = func() time.Time { return time.Unix(0, clock.Load()) }
	if again, yes := s.Head(a.Origin, BreadthFirst); yes || again.ReadyAt != aHead.ReadyAt {
		t.Fatal("restart lost cooldown", again, yes)
	}
	clock.Store(aHead.ReadyAt + 1)
	results := make(chan bool, 2)
	errors := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { allowed, e := s.ClaimOriginProbe(ctx, a); results <- allowed; errors <- e }()
	}
	granted := 0
	for i := 0; i < 2; i++ {
		if <-results {
			granted++
		}
		if e := <-errors; e != nil {
			t.Fatal(e)
		}
	}
	if granted != 1 {
		t.Fatal("recovery probe spacing violated", granted)
	}
	if allowed, e := s.ClaimOriginProbe(ctx, sibling); e != nil || !allowed {
		t.Fatal("probe blocked healthy sibling", allowed, e)
	}
	ready, err := (&SpinePageBackend{Store: s}).ReadyClassHeads(ctx, PageOriginHead{}, 8, BreadthFirst, 0)
	if err != nil || len(ready) != 1 || ready[0].Origin != sibling.Origin {
		t.Fatal("cooling origin remained admission-ready", ready, err)
	}
	recovery := a
	recovery.URL = "http://same.test/recovery"
	page, err := s.Append(ctx, "recovery", []Work{recovery})
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: recovery.URL, RequestID: "healthy"}, HTTPCode: 200, Success: true}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = (&SpinePageBackend{Store: s}).SaveDelivery(ctx, int64(page[0].Sequence), 0, "recovery-delivery", []types.Message{healthy}); err != nil {
		t.Fatal(err)
	}
	if head, yes := s.Head(a.Origin, BreadthFirst); !yes || head.ReadyAt != 0 {
		t.Fatal("healthy response failed to clear cooldown", head, yes)
	}
}

func TestNativeOriginCooldownMetadataPurgesWithoutAffectingOtherSites(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := nativeRetryFixture()
	settings.Limit = 0
	settings.FailureThreshold = 1
	q, err := OpenSpineQueue(ctx, filepath.Join(root, "native"), ReadyQueueOptions{Key: root, Strategy: BreadthFirst, MaxPending: 16, HistoryBytes: 1 << 20, Policy: policy, Retry: &settings}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	a := message.FetcherRequest{URI: "http://blocked.test/a"}
	other := message.FetcherRequest{URI: "http://other.test/b"}
	if n, e := q.Discover(ctx, []message.FetcherRequest{a, other}, true); e != nil || n != 2 {
		t.Fatal(n, e)
	}
	store := q.backends[0].(*SpinePageBackend).Store
	sequence := store.view.Load().Next - 1
	for slot, request := range []message.FetcherRequest{a, other} {
		request.RequestID = types.UUID(fmt.Sprint(slot))
		out, e := types.NewMessage(message.FetcherResponse{FetcherRequest: request, Retryable: true, FailureClass: "timeout", Error: "synthetic timeout"}, types.FetcherResponseType)
		if e != nil {
			t.Fatal(e)
		}
		if e = q.backends[0].SaveDelivery(ctx, int64(sequence), slot, fmt.Sprint(slot), []types.Message{out}); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := policy.Trigger(a.URI, "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	match := func(uri string) bool { return site.Key(uri) == "blocked.test" }
	if err = q.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err = q.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	view, e := store.acquireView()
	if e != nil {
		t.Fatal(e)
	}
	defer view.reader.release()
	if _, closer, e := view.reader.Get(nativeHTTPOriginKey("http://blocked.test")); !errors.Is(e, pebble.ErrNotFound) {
		if closer != nil {
			closer.Close()
		}
		t.Fatal("blocked origin metadata survived", e)
	}
	raw, closer, e := view.reader.Get(nativeHTTPOriginKey("http://other.test"))
	if e != nil {
		t.Fatal("unrelated origin metadata removed", e)
	}
	state, e := decodeNativeHTTPOrigin(raw, "http://other.test")
	closer.Close()
	if e != nil || state.Failures != 1 {
		t.Fatal(state, e)
	}
	if _, e = decodeNativeHTTPOrigin([]byte(`{"Origin":"http://other.test","body":"synthetic undeclared field"}`), "http://other.test"); e == nil {
		t.Fatal("unknown metadata format accepted")
	}
}

func TestNativeOriginOutcomeHonorsExistingRetryableAndSuccessContract(t *testing.T) {
	settings := nativeRetryFixture()
	settings.FailureThreshold = 1
	now := time.Unix(100, 0)
	before := nativeHTTPOrigin{Origin: "http://fixture.test", Failures: 1, Until: now.Add(time.Hour).UnixNano(), ExpiresAt: now.Add(2 * time.Hour).UnixNano()}
	cases := []struct {
		name     string
		response message.FetcherResponse
		failures int
	}{
		{"nonretryable timeout", message.FetcherResponse{FailureClass: "timeout"}, 1},
		{"retryable storage", message.FetcherResponse{Retryable: true, FailureClass: "storage"}, 1},
		{"custom retryable failure", message.FetcherResponse{Retryable: true, FailureClass: "custom"}, 2},
		{"failed 404", message.FetcherResponse{HTTPCode: 404}, 1},
		{"explicit success", message.FetcherResponse{HTTPCode: 200, Success: true}, 0},
		{"retryable takes precedence", message.FetcherResponse{HTTPCode: 200, Success: true, Retryable: true}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nativeOutcomeBackoff(before, tc.response, settings, now.UnixNano(), 2*time.Hour)
			if got.Failures != tc.failures {
				t.Fatal("origin pressure ignored existing response contract", got, tc.failures)
			}
			if tc.failures == 1 && got != before {
				t.Fatal("nonretryable outcome changed cooldown", got, before)
			}
			if tc.failures == 0 && (got.Until != 0 || got.ExpiresAt != 0) {
				t.Fatal("success failed to clear pressure", got)
			}
		})
	}
}
