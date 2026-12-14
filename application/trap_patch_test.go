package application

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/iakinsey/delver/trap"
)

func TestExpandedDefaultsDoNotActivateHistoricalDefinitions(t *testing.T) {
	want := trap.ExpandedSettings{}
	if defaultGuidedFrontierBackend() == OriginFrontierBackend {
		want = trap.ExpandedDefault()
	}
	if defaultNewCrawlDefinition().Traps.Expanded != want {
		t.Fatal("new guided defaults do not match the registered backend capabilities")
	}
	legacy := DefaultCrawlDefinition()
	raw, _ := json.Marshal(legacy)
	decoded, e := decodeDefinition(raw)
	if e != nil || decoded.Traps.Expanded != (trap.ExpandedSettings{}) {
		t.Fatal("opening historical definition activated expanded detection", e)
	}
}

func TestExpandedUnsupportedPipelineFailsPreparation(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://fixture.test/"}
	app, e := CompileCrawl(t.TempDir(), "legacy", d)
	if e != nil {
		t.Fatal(e)
	}
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	app.Config.Traps = &settings
	if _, e = prepareApplication(app); e == nil || !strings.Contains(e.Error(), "requires a native origin frontier") {
		t.Fatal("unsupported global configuration accepted", e)
	}
	app.Config.Traps = nil
	for i, resource := range app.Resources {
		if resource.Type != "frontier_store" {
			continue
		}
		var fields map[string]json.RawMessage
		if e = json.Unmarshal(resource.Parameters, &fields); e != nil {
			t.Fatal(e)
		}
		fields["traps"], _ = json.Marshal(settings)
		app.Resources[i].Parameters, _ = json.Marshal(fields)
	}
	if _, e = prepareApplication(app); e == nil || !strings.Contains(e.Error(), "requires a native origin frontier") {
		t.Fatal("unsupported resource configuration accepted", e)
	}
}

func TestTrapPatchPreservesOpaqueLargeIntegers(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://fixture.test/"}
	a, e := CompileCrawl(t.TempDir(), "patch", d)
	if e != nil {
		t.Fatal(e)
	}
	settings := trap.Default()
	for i, r := range a.Resources {
		if r.Type != "frontier_store" {
			continue
		}
		var p map[string]json.RawMessage
		if e = json.Unmarshal(r.Parameters, &p); e != nil {
			t.Fatal(e)
		}
		p["max_dispatches"] = json.RawMessage(`9007199254740993123`)
		a.Resources[i].Parameters, _ = json.Marshal(p)
	}
	text, _ := json.Marshal(a)
	raw, _ := json.Marshal(map[string]interface{}{"configuration_json": string(text), "settings": map[string]trap.Settings{"frontier": settings}})
	out, e := patchTraps(raw)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(out.(map[string]interface{})["configuration_json"].(string), "9007199254740993123") {
		t.Fatal("custom integer rounded")
	}
}

func TestTrapPatchRejectsConflictingNativeSettings(t *testing.T) {
	a, b := trap.Default(), trap.Default()
	b.Automatic = false
	raw, _ := json.Marshal(map[string]interface{}{
		"configuration_json": `{"resources":[{"name":"a","type":"origin_frontier"},{"name":"b","type":"origin_frontier"}]}`,
		"settings":           map[string]trap.Settings{"a": a, "b": b},
	})
	if _, e := patchTraps(raw); e == nil || !strings.Contains(e.Error(), "share crawl-level") {
		t.Fatal("conflicting shared settings accepted", e)
	}
}
