package application

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/history"
	"github.com/stretchr/testify/require"
)

func TestNativeCompilationResolvesHistoryDefaultsForLiveProcessor(t *testing.T) {
	d := DefaultCrawlDefinition()
	d.Termination.WhenDrained = true
	app := config.Application{Workers: []config.Worker{{Name: "extract", Type: "composite_extractor", Parameters: json.RawMessage(`{"enabled":["title"]}`)}}}
	next, err := originPipeline(t.TempDir(), d, app)
	require.NoError(t, err)
	var options struct {
		History history.Options `json:"history"`
	}
	require.NoError(t, json.Unmarshal(next.Workers[0].Parameters, &options))
	require.Equal(t, int64(8<<20), options.History.SegmentBytes)
}

func TestNewNativeExpertPreservesSharedHistoryOwnership(t *testing.T) {
	root := t.TempDir()
	app := config.Application{Resources: []config.Resource{{Name: "requests", Type: "origin_frontier", Parameters: json.RawMessage(`{"path":"/preview/native"}`)}}, Workers: []config.Worker{
		{Name: "extract", Type: "frontier_next_processor", Parameters: json.RawMessage(`{"path":"/preview/results.jsonl","opaque":9007199254740993123}`)},
		{Name: "save", Type: "jsonl_sink", Parameters: json.RawMessage(`{"path":"/preview/results.jsonl","opaque":9007199254740993123}`)},
		{Name: "other", Type: "jsonl_sink", Parameters: json.RawMessage(`{"path":"/preview/other.jsonl"}`)},
	}}
	run := CrawlRun{Expert: &app}
	require.NoError(t, prepareNewRunBackend(root, &run))
	relocated := relocatePipeline(*run.Expert, root)
	var paths []string
	for _, worker := range relocated.Workers {
		var params struct{ Path string }
		require.NoError(t, json.Unmarshal(worker.Parameters, &params))
		paths = append(paths, params.Path)
	}
	require.Equal(t, paths[0], paths[1])
	require.NotEqual(t, paths[0], paths[2])
	relative, err := filepath.Rel(root, paths[0])
	require.NoError(t, err)
	require.False(t, strings.HasPrefix(relative, ".."))
	require.Contains(t, string(relocated.Workers[0].Parameters), "9007199254740993123")
	require.Contains(t, string(app.Workers[0].Parameters), "/preview/results.jsonl", "caller pipeline mutated")
	require.Equal(t, "save", historyOutputWorkers(relocated)[0].Name, "legacy import identity changed")
	require.Len(t, historyOutputWorkers(relocated), 2)
}

func TestHistoryOutputDiscoveryIncludesNativeWithoutDuplicatingLegacyAliases(t *testing.T) {
	app := config.Application{Workers: []config.Worker{
		{Name: "extract", Type: "frontier_next_processor", Parameters: json.RawMessage(`{"path":"/owned/shared.jsonl"}`)},
		{Name: "save", Type: "jsonl_sink", Parameters: json.RawMessage(`{"path":"/owned/shared.jsonl"}`)},
		{Name: "native-only", Type: "frontier_next_processor", Parameters: json.RawMessage(`{"path":"/owned/other.jsonl"}`)},
	}}
	outputs := historyOutputWorkers(app)
	require.Len(t, outputs, 2)
	require.Equal(t, "save", outputs[0].Name)
	require.Equal(t, "native-only", outputs[1].Name)
}
