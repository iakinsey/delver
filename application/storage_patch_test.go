package application

import (
	"encoding/json"
	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestStoragePatchRoundTripAndBoundaries(t *testing.T) {
	RegisterResource("storage_fixture", func(json.RawMessage) (interface{}, error) { return nil, nil }, ContentMetadataOnly)
	defer RegisterResource("storage_fixture", nil, ContentMetadataOnly)
	d := DefaultCrawlDefinition()
	d.Seeds = []string{"http://fixture.invalid/"}
	app, e := CompileCrawl(t.TempDir(), "run", d)
	require.NoError(t, e)
	app.Resources = append(app.Resources, config.Resource{Name: "custom", Type: "storage_fixture", Parameters: json.RawMessage(`{"opaque":18446744073709551615}`)})

	raw, e := json.Marshal(app)
	require.NoError(t, e)
	var sink, store string
	for _, r := range app.Resources {
		if r.Type == "frontier_store" {
			store = r.Name
		}
	}
	for _, w := range app.Workers {
		if w.Type == "jsonl_sink" {
			sink = w.Name
		}
	}
	for _, n := range []int64{1 << 20, 64 << 20, (1 << 20) - 1, (64 << 20) + 1} {
		req, _ := json.Marshal(map[string]interface{}{"configuration_json": string(raw), "reclamation": map[string]frontier.Reclamation{store: frontier.DefaultReclamation()}, "history": map[string]history.Options{sink: {Enabled: true, SegmentBytes: n}}})
		result, e := patchStorage(req)
		if n < 1<<20 || n > 64<<20 {
			require.Error(t, e)
			continue
		}
		require.NoError(t, e)
		text := result.(map[string]interface{})["configuration_json"].(string)
		require.Contains(t, text, "18446744073709551615")
		_, e = Decode(strings.NewReader(text))
		require.NoError(t, e)
	}
}

func TestLegacyGuidedStorageDefaultsCompileToEffectiveSettings(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.Reclamation = frontier.Reclamation{}
	d.History = history.Options{}
	d.Seeds = []string{"http://fixture.invalid/"}
	app, e := CompileCrawl(t.TempDir(), "run", d)
	require.NoError(t, e)
	for _, r := range app.Resources {
		if r.Type == "frontier_store" {
			var p frontier.StoreParams
			require.NoError(t, json.Unmarshal(r.Parameters, &p))
			require.Equal(t, frontier.DefaultReclamation(), p.Reclamation)
		}
	}
	require.Equal(t, frontier.Reclamation{}, d.Reclamation, "compilation must not rewrite the original historical definition")
}
