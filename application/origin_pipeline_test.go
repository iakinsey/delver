package application

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/trap"
	"github.com/stretchr/testify/require"
)

func TestExpandedTrapRegistryFenceCoversSavedDraftHistoricalAndExpertSettings(t *testing.T) {
	d := DefaultCrawlDefinition()
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	d.Traps = &settings
	for name, record := range map[string]*CrawlRecord{
		"saved":    {Definition: d},
		"draft":    {Draft: &d},
		"history":  {Runs: []CrawlRun{{Definition: d}}},
		"expert":   {Expert: &config.Application{Config: config.Config{Traps: &settings}}},
		"resource": {Expert: &config.Application{Resources: []config.Resource{{Parameters: json.RawMessage(`{"strategy":"trap_survey","opaque":9007199254740993123}`)}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if record.Definition.Name == "" {
				record.Definition = DefaultCrawlDefinition()
			}
			records := map[string]*CrawlRecord{"crawl": record}
			version, e := originRegistryVersion(7, records)
			require.NoError(t, e)
			require.Equal(t, 8, version)
			w, e := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir(), MaintenanceOnly: true})
			require.NoError(t, e)
			defer w.Close()
			raw, e := json.Marshal(workspaceRegistry{Version: 7, Settings: w.settings, Crawls: records})
			require.NoError(t, e)
			require.ErrorContains(t, w.loadRegistry(raw), "workspace schema 8")
			raw, e = json.Marshal(workspaceRegistry{Version: 8, Settings: w.settings, Crawls: records})
			require.NoError(t, e)
			require.NoError(t, w.loadRegistry(raw))
			require.Equal(t, 8, w.registryVersion)
			version, e = originRegistryVersion(8, nil)
			require.NoError(t, e)
			require.Equal(t, 8, version, "historical schema fencing must remain sticky")
		})
	}
}

func TestOriginRegistryVersionFencesUnknownAndLegacyReaders(t *testing.T) {
	records := map[string]*CrawlRecord{"crawl": {Definition: DefaultCrawlDefinition(), Runs: []CrawlRun{{ID: "run", Definition: DefaultCrawlDefinition(), FrontierBackend: OriginFrontierBackend}}}}
	v, e := originRegistryVersion(5, records)
	require.NoError(t, e)
	require.Equal(t, 6, v)
	records["crawl"].Runs[0].FrontierBackend = "unknown"
	_, e = originRegistryVersion(5, records)
	require.Error(t, e)
	records["crawl"].Runs[0].FrontierBackend = OriginFrontierBackend
	w, e := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir()})
	require.NoError(t, e)
	defer w.Close()
	raw, e := json.Marshal(workspaceRegistry{Version: 5, Settings: w.settings, Crawls: records})
	require.NoError(t, e)
	require.ErrorContains(t, w.loadRegistry(raw), "requires workspace schema 6")
	raw, e = json.Marshal(workspaceRegistry{Version: 6, Settings: w.settings, Crawls: records})
	require.NoError(t, e)
	require.NoError(t, w.loadRegistry(raw))
	require.Equal(t, 6, w.registryVersion)
}

func TestRetiredFrontierReferencesRequireOwnedRegistryFormat(t *testing.T) {
	name := "frontier-archive-" + strings.Repeat("a", 64)
	records := map[string]*CrawlRecord{"crawl": {Definition: DefaultCrawlDefinition(), Runs: []CrawlRun{{ID: "run", Definition: DefaultCrawlDefinition(), FrontierArchives: []string{name}}}}}
	version, err := originRegistryVersion(6, records)
	require.NoError(t, err)
	require.Equal(t, 7, version)
	w, err := NewWorkspace(context.Background(), Options{DataDirectory: t.TempDir(), MaintenanceOnly: true})
	require.NoError(t, err)
	defer w.Close()
	raw, err := json.Marshal(workspaceRegistry{Version: 6, Settings: w.settings, Crawls: records})
	require.NoError(t, err)
	require.ErrorContains(t, w.loadRegistry(raw), "requires workspace schema 7")
	raw, err = json.Marshal(workspaceRegistry{Version: 7, Settings: w.settings, Crawls: records})
	require.NoError(t, err)
	require.NoError(t, w.loadRegistry(raw))
	for _, invalid := range []string{"../outside", name + "/child", "frontier-archive-" + strings.Repeat("g", 64)} {
		records["crawl"].Runs[0].FrontierArchives = []string{invalid}
		_, err = originRegistryVersion(7, records)
		require.Error(t, err)
	}
	records["crawl"].Runs[0].FrontierArchives = []string{name, name}
	_, err = originRegistryVersion(7, records)
	require.Error(t, err)
}

func TestOriginPreparationCannotFlattenExpertOrIgnoreUnknownBackend(t *testing.T) {
	_, e := prepareRunPipeline(t.TempDir(), CrawlRun{FrontierBackend: "unknown"})
	require.ErrorContains(t, e, "unsupported frontier backend")
}

func TestNativeExpertStorageCannotReplaceOwnedFrontier(t *testing.T) {
	root := t.TempDir()
	for _, test := range []struct{ kind, path string }{{"origin_frontier", root + "/origin-frontier"}, {"crawl_queue", root + "/origin-frontier"}, {"origin_frontier", root + "/replacement"}} {
		app := config.Application{Resources: []config.Resource{{Name: "requests", Type: test.kind}}}
		app.Resources[0].Parameters, _ = json.Marshal(map[string]interface{}{"path": test.path, "opaque": json.Number("9007199254740993")})
		err := validateNativeRunStorage(root, app)
		if test.kind == "origin_frontier" && test.path == root+"/origin-frontier" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, "owned origin_frontier")
		}
	}
	require.ErrorContains(t, validateNativeRunStorage(root, config.Application{}), "owned origin_frontier")
}

func TestNewNativeExpertPinsOnlyOwnedStorageAndPreservesOpaqueJSON(t *testing.T) {
	root := t.TempDir()
	app := config.Application{Resources: []config.Resource{{Name: "requests", Type: "origin_frontier", Parameters: json.RawMessage(`{"path":"/preview/native","opaque":9007199254740993,"shards":2}`)}}}
	run := CrawlRun{Expert: &app}
	require.NoError(t, prepareNewRunBackend(root, &run))
	require.Equal(t, OriginFrontierBackend, run.FrontierBackend)
	require.NoError(t, validateNativeRunStorage(root, *run.Expert))
	require.Contains(t, string(run.Expert.Resources[0].Parameters), `9007199254740993`)
	require.Contains(t, string(run.Expert.Resources[0].Parameters), `"shards":2`)
	require.Contains(t, string(app.Resources[0].Parameters), `/preview/native`, "caller pipeline was mutated")
	app.Resources = append(app.Resources, app.Resources[0])
	run = CrawlRun{Expert: &app}
	require.ErrorContains(t, prepareNewRunBackend(root, &run), "exactly one requests")
	legacy := config.Application{Resources: []config.Resource{{Name: "requests", Type: "custom_queue", Parameters: json.RawMessage(`{"opaque":9007199254740993}`)}}}
	run = CrawlRun{Expert: &legacy}
	require.NoError(t, prepareNewRunBackend(root, &run))
	require.Empty(t, run.FrontierBackend)
	require.Equal(t, legacy, *run.Expert)
}

func TestIncompleteOriginMigrationCannotResumeLegacyOrNative(t *testing.T) {
	for _, backend := range []string{"", OriginFrontierBackend} {
		run := CrawlRun{FrontierBackend: backend, FrontierMigration: "interrupted-operation"}
		_, e := prepareRunPipeline(t.TempDir(), run)
		require.ErrorContains(t, e, "must finish before this run can start")
		version, e := originRegistryVersion(5, map[string]*CrawlRecord{"crawl": {Runs: []CrawlRun{run}}})
		require.NoError(t, e)
		require.Equal(t, 6, version)
	}
}

func TestOriginPreparationRejectsUnsupportedQueueBudget(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.RequestQueueCacheMB = 1025
	_, err := originPipeline(t.TempDir(), d, config.Application{})
	require.ErrorContains(t, err, "between 16 and 1024 MiB")
}

func TestOriginRecoveryReplaysSavedFetcherOutputsToExtraction(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.Retention = frontier.Retention{}
	d.Termination.WhenDrained = true
	app, err := originPipeline(t.TempDir(), d, config.Application{})
	require.NoError(t, err)
	found := false
	for _, worker := range app.Workers {
		if worker.Name != "recover_requests" {
			continue
		}
		found = true
		require.Equal(t, "legacy_requests", worker.Inbox)
		require.Equal(t, "fetched", worker.Outbox)
	}
	require.True(t, found)
}

func TestOriginPreparationPreservesSupportedQueueBudgets(t *testing.T) {
	for _, budget := range []int{0, 16, 17, 64, 128, 1024} {
		d := DefaultCrawlDefinition()
		d.RequestQueueCacheMB = budget
		d.Retention = frontier.Retention{}
		d.Termination.WhenDrained = true
		app, err := originPipeline(t.TempDir(), d, config.Application{Resources: []config.Resource{{Name: "requests"}}})
		require.NoError(t, err)
		found := false
		for _, resource := range app.Resources {
			if resource.Type != "origin_frontier" {
				continue
			}
			found = true
			var params struct {
				Cache int `json:"cache_budget_mb"`
			}
			require.NoError(t, json.Unmarshal(resource.Parameters, &params))
			expected := budget
			if expected == 0 {
				expected = 64
			}
			require.Equal(t, expected, params.Cache)
		}
		require.True(t, found)
	}
}

func TestOriginPreparationForwardsFiniteRetentionAndPeriodicRevisits(t *testing.T) {
	for _, drained := range []bool{true, false} {
		d := DefaultCrawlDefinition()
		d.Termination.WhenDrained = drained
		d.Revisit = "37m"
		app, err := originPipeline(t.TempDir(), d, config.Application{Resources: []config.Resource{{Name: "requests"}}})
		require.NoError(t, err)
		for _, resource := range app.Resources {
			if resource.Type != "origin_frontier" {
				continue
			}
			var params struct {
				Retention frontier.Retention `json:"retention"`
				Revisit   frontier.Lifetime  `json:"revisit_after"`
			}
			require.NoError(t, json.Unmarshal(resource.Parameters, &params))
			require.Equal(t, d.Retention, params.Retention)
			if drained {
				require.Zero(t, params.Revisit)
			} else {
				require.Equal(t, frontier.Lifetime(37*time.Minute), params.Revisit)
			}
		}
	}
	d := DefaultCrawlDefinition()
	d.Revisit = "invalid"
	d.Termination.WhenDrained = false
	_, err := originPipeline(t.TempDir(), d, config.Application{})
	require.ErrorContains(t, err, "revisit interval")
}
