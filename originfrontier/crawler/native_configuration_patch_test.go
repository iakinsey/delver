package crawler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/application"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/repetition"
)

func TestNativeExpertConfigurationPatchesPreserveSettingsAndLargeIntegers(t *testing.T) {
	RegisterNative()
	w, err := application.NewWorkspace(context.Background(), application.Options{DataDirectory: t.TempDir(), MaintenanceOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	d := application.DefaultCrawlDefinition()
	d.Seeds = []string{"http://fixture.test/"}
	app, err := application.CompileOriginCrawl(t.TempDir(), "run", d)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range app.Resources {
		if r.Type == "origin_frontier" {
			var fields map[string]json.RawMessage
			if err = json.Unmarshal(r.Parameters, &fields); err != nil {
				t.Fatal(err)
			}
			fields["opaque"] = json.RawMessage("9007199254740993123")
			app.Resources[i].Parameters, _ = json.Marshal(fields)
		}
	}
	raw, _ := json.Marshal(app)
	pipeline := string(raw)
	patch := func(action string, fields map[string]interface{}) config.Application {
		t.Helper()
		fields["configuration_json"] = pipeline
		out := migrationWorkspaceCall(t, w, action, fields)
		text := out["configuration_json"].(string)
		if !strings.Contains(text, "9007199254740993123") {
			t.Fatal("patch changed opaque integer", action)
		}
		var next config.Application
		if err = json.Unmarshal([]byte(text), &next); err != nil {
			t.Fatal(err)
		}
		pipeline = text
		return next
	}
	for _, n := range []int{16, 1024} {
		next := patch("patch_queue_cache", map[string]interface{}{"budgets": map[string]int{"requests": n}})
		for _, r := range next.Resources {
			if r.Type == "origin_frontier" {
				var p struct {
					Cache int `json:"cache_budget_mb"`
				}
				json.Unmarshal(r.Parameters, &p)
				if p.Cache != n {
					t.Fatal("native cache patch ignored", p)
				}
			}
		}
	}
	for _, mode := range []string{"off", "observe", "deprioritize"} {
		s := repetition.Default()
		s.Mode = mode
		next := patch("patch_repeated_pages", map[string]interface{}{"settings": map[string]repetition.Settings{"requests": s}})
		if next.Config.RepeatedPages == nil || *next.Config.RepeatedPages != s {
			t.Fatal("native repeated settings ignored", next.Config.RepeatedPages)
		}
	}
	p := flow.Default()
	p.Mode = "fixed"
	p.Concurrency = 3
	p.RetryShare = .2
	next := patch("patch_fetch", map[string]interface{}{"fetch": p})
	for _, r := range next.Resources {
		if r.Type == "origin_frontier" {
			var v struct {
				Retry frontier.RetryPolicy `json:"retry"`
			}
			json.Unmarshal(r.Parameters, &v)
			if v.Retry.Share != p.RetryShare {
				t.Fatal("native retry patch ignored", v)
			}
		}
	}
	enabled := history.Options{Enabled: true, SegmentBytes: 2 << 20}
	reclamation := frontier.DefaultReclamation()
	reclamation.Interval = frontier.Lifetime(50 * time.Second)
	next = patch("patch_storage", map[string]interface{}{"history": map[string]history.Options{"extract": enabled}, "reclamation": map[string]frontier.Reclamation{"legacy_frontier": reclamation}})
	writers := 0
	for _, r := range next.Workers {
		if r.Type == "jsonl_sink" || r.Type == "frontier_next_processor" {
			var v struct {
				History history.Options `json:"history"`
			}
			json.Unmarshal(r.Parameters, &v)
			if v.History.Enabled != enabled.Enabled || v.History.SegmentBytes != enabled.SegmentBytes {
				t.Fatal("shared output has inconsistent compression", r.Name, v)
			}
			writers++
		}
	}
	if writers != 2 {
		t.Fatal("fixture lost live/recovery writers", writers)
	}
	for _, r := range next.Resources {
		if r.Type == "origin_backlog" {
			var v struct {
				Reclamation frontier.Reclamation `json:"reclamation"`
			}
			json.Unmarshal(r.Parameters, &v)
			if v.Reclamation != reclamation {
				t.Fatal("backlog reclamation patch ignored", v)
			}
		}
	}
	// Conflicting values for one physical history destination fail explicitly.
	request, _ := json.Marshal(map[string]interface{}{"configuration_json": pipeline, "history": map[string]history.Options{"extract": enabled, "save": {Enabled: false, SegmentBytes: 8 << 20}}})
	if _, err = w.HandleCrawls(context.Background(), "patch_storage", request); err == nil {
		t.Fatal("conflicting shared history settings accepted")
	}
}
