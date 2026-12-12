package message

import (
	"encoding/json"
	"github.com/iakinsey/delver/types"
	"strings"
	"testing"
)

func TestAnalysisCompletionIdentityAndStrictCodec(t *testing.T) {
	response := FetcherResponse{FetcherRequest: FetcherRequest{URI: "https://site.test/a", RequestID: "request", QueuedAt: 1, Attempt: 2}, StoreKey: "body", ContentMD5: "hash", Timestamp: 3}
	m, _ := types.NewMessage(response, types.FetcherResponseType)
	scope := strings.Repeat("a", 64)
	c, e := NewAnalysisCompletion(m, scope)
	if e != nil {
		t.Fatal(e)
	}
	replay := m
	replay.DeliveryID = "another-lease"
	replay.Attempts = 6
	same, e := NewAnalysisCompletion(replay, scope)
	if e != nil || same != c {
		t.Fatal("lease changed identity", same, e)
	}
	for _, change := range []func(*FetcherResponse){func(r *FetcherResponse) { r.Timestamp++ }, func(r *FetcherResponse) { r.StoreKey = "other" }, func(r *FetcherResponse) { r.RequestID = "other" }, func(r *FetcherResponse) { r.EffectiveURI = "https://redirect.test/" }, func(r *FetcherResponse) { r.ContentMD5 = "other" }, func(r *FetcherResponse) { r.Attempt++ }, func(r *FetcherResponse) { r.HTTPCode = 503 }, func(r *FetcherResponse) { r.Depth++ }, func(r *FetcherResponse) { r.Header = map[string][]string{"Content-Type": {"text/plain"}} }} {
		other := response
		change(&other)
		replay.Message, _ = json.Marshal(other)
		got, e := NewAnalysisCompletion(replay, scope)
		if e != nil || got.Key == c.Key {
			t.Fatal("different response reused completion", got, e)
		}
	}
	other, e := NewAnalysisCompletion(m, strings.Repeat("b", 64))
	if e != nil || other.Key == c.Key {
		t.Fatal("changed contract reused completion", e)
	}
	incomplete, _ := json.Marshal(c)
	if _, e := DecodeAnalysisCompletion(incomplete); e == nil {
		t.Fatal("unfinished receipt accepted as durable state")
	}
	c.CompletedAt = 10
	raw, _ := json.Marshal(c)
	if got, e := DecodeAnalysisCompletion(raw); e != nil || got != c {
		t.Fatal(got, e)
	}
	for _, raw := range [][]byte{append(raw, []byte(" {}")...), []byte(strings.Replace(string(raw), `"version":1`, `"version":2`, 1)), []byte(strings.Replace(string(raw), `"version":1`, `"extra":true,"version":1`, 1))} {
		if _, e := DecodeAnalysisCompletion(raw); e == nil {
			t.Fatal("invalid proof accepted")
		}
	}
	response.StoreKey = ""
	response.RequestID = ""
	m.Message, _ = json.Marshal(response)
	if _, e := NewAnalysisCompletion(m, scope); e != ErrAnalysisCompletionUnavailable {
		t.Fatal(e)
	}
}

func TestAnalysisCompletionIncludesPreExtractedFeaturesAndLargeIntegers(t *testing.T) {
	response := FetcherResponse{FetcherRequest: FetcherRequest{URI: "https://fixture.test/", RequestID: "request"}, StoreKey: "body", Header: map[string][]string{"Authorization": {"Bearer synthetic-secret"}}}
	payload := CompositeAnalysis{FetcherResponse: response, Features: map[string]interface{}{"opaque": json.RawMessage(`9007199254740993123`)}}
	input, e := types.NewMessage(payload, types.CompositeAnalysisType)
	if e != nil {
		t.Fatal(e)
	}
	first, e := NewAnalysisCompletion(input, strings.Repeat("a", 64))
	if e != nil {
		t.Fatal(e)
	}
	payload.Features["opaque"] = json.RawMessage(`9007199254740993124`)
	input.Message, _ = json.Marshal(payload)
	second, e := NewAnalysisCompletion(input, strings.Repeat("a", 64))
	if e != nil || first.Key == second.Key {
		t.Fatal("pre-extracted features lost identity", e)
	}
	raw, _ := json.Marshal(first)
	if strings.Contains(string(raw), "synthetic-secret") || strings.Contains(string(raw), "900719925474099") {
		t.Fatal("receipt retained input contents")
	}
}
