package frontiercodec

import (
	"context"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
	"strings"
	"testing"
)

func TestGatewayOwnerKeepsRepresentativesAndReplays(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := trap.Default()
	for n := 0; n < 8; n++ {
		event := GatewayOwnerEvent{Identity: fmt.Sprint(n), Observation: frontier.GatewayObservation{Site: fmt.Sprintf("gateway-%d.test", n), Destination: "https://destination.test/", ID: strings.Repeat("a", 64)}, Settings: settings, At: int64(n + 1)}
		result, e := PrepareGatewayOwnerEvent(ctx, reader, event)
		if e != nil {
			t.Fatal(e)
		}
		if (result.Decision != nil) != (n >= 5) {
			t.Fatal("representative policy changed", n, result.Decision)
		}
		if result.Decision != nil && (result.Decision.Gateway == nil || result.Decision.Gateway.Members != n+1 || len(result.Decision.Gateway.Representatives) != 5) {
			t.Fatal("gateway report missing", result.Decision)
		}
		applyOwnerRows(reader, result.Mutations)
		replay, e := PrepareGatewayOwnerEvent(ctx, reader, event)
		if e != nil || !replay.Replay || len(replay.Mutations) != 0 || (replay.Decision != nil) != (n >= 5) {
			t.Fatal("replay changed gateway", e)
		}
	}
	exempt := GatewayOwnerEvent{Identity: "exempt", Observation: frontier.GatewayObservation{Site: "exempt.test", Destination: "https://destination.test/", ID: strings.Repeat("a", 64)}, Settings: settings, At: 20, Allowed: true}
	result, e := PrepareGatewayOwnerEvent(ctx, reader, exempt)
	if e != nil || result.Decision != nil {
		t.Fatal("exemption ignored", e)
	}
	applyOwnerRows(reader, result.Mutations)
	exempt.Identity = "reenabled"
	exempt.Allowed = false
	result, e = PrepareGatewayOwnerEvent(ctx, reader, exempt)
	if e != nil || result.Decision == nil {
		t.Fatal("reenable failed", e)
	}
}
