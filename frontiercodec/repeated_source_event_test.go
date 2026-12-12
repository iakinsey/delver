package frontiercodec

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

func TestRepeatedSourceAssignmentsConvergeWithoutRecounting(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("a.example.test", 1)
	p.Site = site.Key(p.URI)
	event := RepeatedSourceEvent{Identity: "one", FamilyID: strings.Repeat("f", 64), Settings: settings, Profile: p}
	first, err := PrepareRepeatedSourceEvent(ctx, reader, event)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, first.Mutations)
	if len(first.State.Window) != 1 || first.State.Family != event.FamilyID || first.State.Samples != 1 || first.State.Eligible != 1 {
		t.Fatal(first.State)
	}
	replay, err := PrepareRepeatedSourceEvent(ctx, reader, event)
	if err != nil || !replay.Replay || len(replay.Mutations) != 0 {
		t.Fatal("source replay rewrote state", replay, err)
	}
	event.FamilyID = strings.Repeat("0", 64)
	converged, err := PrepareRepeatedSourceEvent(ctx, reader, event)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, converged.Mutations)
	if len(converged.State.Window) != 1 || converged.State.Family != event.FamilyID || converged.State.Eligible != 1 {
		t.Fatal("reassignment added an observation", converged.State)
	}
	if len(converged.Hosts) != 1 || converged.Hosts[0].Host != "a.example.test" || converged.Hosts[0].Family != event.FamilyID {
		t.Fatal(converged.Hosts)
	}
	event.FamilyID = strings.Repeat("f", 64)
	if _, err := PrepareRepeatedSourceEvent(ctx, reader, event); err == nil {
		t.Fatal("source assignment oscillated")
	}
	event.FamilyID = strings.Repeat("0", 64)
	event.Profile.Timestamp++
	if _, err := PrepareRepeatedSourceEvent(ctx, reader, event); err == nil {
		t.Fatal("changed delivery payload accepted")
	}
}

func TestRepeatedSourceBoundsWindowAndKeepsExactHostRouting(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	settings.SiteWindow = 3
	family := strings.Repeat("a", 64)
	var first RepeatedSourceEvent
	var state RepeatedSourceTransition
	for i, host := range []string{"a.example.test", "a.example.test", "b.example.test", "b.example.test", "b.example.test"} {
		p := repeatedOwnerProfile(host, int64(i+1))
		p.Site = site.Key(p.URI)
		event := RepeatedSourceEvent{Identity: fmt.Sprint(i), FamilyID: family, Settings: settings, Profile: p}
		if i == 0 {
			first = event
		}
		var err error
		state, err = PrepareRepeatedSourceEvent(ctx, reader, event)
		if err != nil {
			t.Fatal(err)
		}
		applyOwnerRows(reader, state.Mutations)
		if state.State.Samples > 3 {
			t.Fatal("unbounded source window")
		}
	}
	if len(state.State.Window) != 3 || state.State.Samples != 3 || state.State.Site != "example.test" {
		t.Fatal(state.State)
	}
	routingRaw, err := reader.Get(ctx, []byte("native/repeated-host-routing/example.test"))
	if err != nil {
		t.Fatal(err)
	}
	var routing frontier.HostRouting
	if err := json.Unmarshal(routingRaw, &routing); err != nil {
		t.Fatal(err)
	}
	if routing.Hosts["b.example.test"] != family {
		t.Fatal("exact host lost membership", routing)
	}
	if _, found := routing.Hosts["a.example.test"]; found {
		t.Fatal("evicted sibling inherited membership", routing)
	}
	zeroed := false
	for _, h := range state.Hosts {
		if h.Host == "a.example.test" && h.Samples == 0 && h.Family == "" {
			zeroed = true
		}
	}
	if !zeroed {
		t.Fatal("evicted host projection not cleared", state.Hosts)
	}
	first.FamilyID = strings.Repeat("0", 64)
	older, err := PrepareRepeatedSourceEvent(ctx, reader, first)
	if err != nil {
		t.Fatal(err)
	}
	if len(older.State.Window) != 3 || older.State.Window[0].Timestamp != 3 {
		t.Fatal("old assignment resurrected evicted observation", older.State)
	}
}

func TestRepeatedSourceUnknownContentExpiresPreviousFamily(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	settings.SiteWindow = 3
	p := repeatedOwnerProfile("site.test", 1)
	for i := 0; i < 4; i++ {
		event := RepeatedSourceEvent{Identity: fmt.Sprint(i), Settings: settings, Profile: p}
		event.Profile.Timestamp = int64(i + 1)
		if i == 0 {
			event.FamilyID = strings.Repeat("a", 64)
		} else {
			event.Reason = "text_unavailable"
			event.Profile.Text = nil
		}
		state, err := PrepareRepeatedSourceEvent(ctx, reader, event)
		if err != nil {
			t.Fatal(err)
		}
		applyOwnerRows(reader, state.Mutations)
		if i == 3 && (state.State.Family != "" || state.State.Eligible != 0 || state.State.Samples != 3) {
			t.Fatal("old family survived unknown material", state.State)
		}
	}
	invalid := RepeatedSourceEvent{Identity: "bad", FamilyID: strings.Repeat("a", 64), Settings: settings, Profile: p}
	invalid.Profile.Text = nil
	if _, err := PrepareRepeatedSourceEvent(ctx, reader, invalid); err == nil {
		t.Fatal("incomplete profile assigned a family")
	}
	invalid.Profile = p
	invalid.Profile.URI = "https://user:secret@site.test/page"
	if _, err := PrepareRepeatedSourceEvent(ctx, reader, invalid); err == nil {
		t.Fatal("credential-bearing source accepted")
	}
}

func TestRepeatedSourceFreezesPublicationClassAcrossReplayAndConvergence(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("source.test", 1)
	input := RepeatedSourceEvent{Identity: "one", FamilyID: strings.Repeat("f", 64), Settings: settings, Profile: p}
	first, err := PrepareRepeatedSourceEvent(ctx, reader, input)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, first.Mutations)
	input.AdmissionRepeated = true
	replay, err := PrepareRepeatedSourceEvent(ctx, reader, input)
	if err != nil || !replay.Replay || replay.AdmissionRepeated {
		t.Fatal("replay changed initial publication class", replay, err)
	}
	input.FamilyID = strings.Repeat("0", 64)
	converged, err := PrepareRepeatedSourceEvent(ctx, reader, input)
	if err != nil || converged.AdmissionRepeated {
		t.Fatal("convergence changed publication identity", converged, err)
	}
	applyOwnerRows(reader, converged.Mutations)
	pinned, err := ReadRepeatedSourceReplay(ctx, reader, input.Identity, p, settings)
	if err != nil || !pinned.Found || pinned.Repeated || pinned.FamilyID != input.FamilyID {
		t.Fatal("pinned decision lost convergence", pinned, err)
	}
	p.Timestamp++
	if _, err := ReadRepeatedSourceReplay(ctx, reader, input.Identity, p, settings); err == nil {
		t.Fatal("pinned decision accepted changed analysis")
	}
}

func TestRepeatedSourceHistoricalObservationCannotDisplaceNewerPage(t *testing.T) {
	ctx := context.Background()
	reader := codecScopeReader{}
	settings := repetition.Default()
	p := repeatedOwnerProfile("site.test", 100)
	live := RepeatedSourceEvent{Identity: "newer", FamilyID: strings.Repeat("a", 64), Settings: settings, Profile: p}
	state, err := PrepareRepeatedSourceEvent(ctx, reader, live)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, state.Mutations)
	old := live
	old.Identity = "historical"
	old.Profile.Timestamp = 1
	old.FamilyID = strings.Repeat("b", 64)
	old.AdmissionRepeated = true
	state, err = PrepareRepeatedSourceEvent(ctx, reader, old)
	if err != nil {
		t.Fatal(err)
	}
	applyOwnerRows(reader, state.Mutations)
	if len(state.State.Window) != 1 || state.State.Window[0].Timestamp != 100 || state.State.Family != live.FamilyID || state.AdmissionRepeated {
		t.Fatal("old history changed current host decision", state)
	}
	replay, err := ReadRepeatedSourceReplay(ctx, reader, old.Identity, old.Profile, settings)
	if err != nil || !replay.Found || replay.Repeated {
		t.Fatal("ignored history did not retain a stable normal replay", replay, err)
	}
}
