package recovery

import (
	"context"
	"encoding/json"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func retentionCopySpec(t *testing.T) content.CopySpec {
	t.Helper()
	rules := []protection.Rule{{ID: "synthetic", Enabled: true, Phrases: []string{"harmless synthetic indicator"}}}
	p, e := protection.AssessmentSnapshot(1, rules)
	require.NoError(t, e)
	return content.CopySpec{ID: "copy", Host: "fixture", CrawlID: "crawl", RunID: "run", Configuration: strings.Repeat("a", 64), OwnerSource: "/project/crawls/crawl/runs/run/results.jsonl", RulesVersion: 1, Rules: rules, RulesDigest: p.RulesDigest(), Repeated: repetition.Default()}
}

func TestOfflineCopyParityGateRejectsMissingOrContradictoryCertificates(t *testing.T) {
	spec := retentionCopySpec(t)
	prepared := content.CopyProof{ID: spec.ID, Host: spec.Host, Path: "/project/copy.tar", Before: strings.Repeat("c", 64), CrawlID: spec.CrawlID, RunID: spec.RunID, Configuration: spec.Configuration, ParityPassed: true}
	for _, test := range []struct {
		name, baseline, evidence string
		record, shadow, valid    bool
	}{
		{name: "record", record: true, valid: true},
		{name: "legacy", shadow: true, baseline: "matching", evidence: "matching", valid: true},
		{name: "missing"},
		{name: "empty legacy", shadow: true},
		{name: "mismatched legacy", shadow: true, baseline: "before", evidence: "after"},
		{name: "contradictory", record: true, shadow: true, baseline: "before", evidence: "after"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gate := content.CopyGate{CrawlID: spec.CrawlID, RunID: spec.RunID, Configuration: spec.Configuration, RecordParityComplete: test.record, ShadowComplete: test.shadow, Baseline: test.baseline, Evidence: test.evidence, Copies: []content.CopyProof{prepared}}
			err := validateCopyGate(spec, prepared, gate)
			if test.valid {
				require.NoError(t, err)
				gate.Copies = nil
				require.Error(t, validateCopyGate(spec, prepared, gate), "a complete run gate cannot replace the copy inventory")
			} else {
				require.Error(t, err)
			}
		})
	}
}
func copyRecord(t *testing.T) []byte {
	t.Helper()
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"text": "ordinary synthetic body", "ngram": map[int][][]string{1: {{"ordinary"}}, 3: {{"ordinary", "synthetic", "body"}}}, "title": "Metadata", "opaque": json.Number("18446744073709551615")}}
	payload, e := json.Marshal(c)
	require.NoError(t, e)
	raw, e := json.Marshal(types.Message{MessageType: types.CompositeAnalysisType, Message: payload})
	require.NoError(t, e)
	return append(raw, '\n')
}
func TestOfflineTextCopyPreparationGatesAtomicRemoval(t *testing.T) {
	for _, variant := range []string{"jsonl", "tar", "direct-jsonl", "direct-tar"} {
		format := strings.TrimPrefix(variant, "direct-")
		t.Run(variant, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			path := filepath.Join(root, "copy."+format)
			record := copyRecord(t)
			if strings.HasPrefix(variant, "direct-") {
				var envelope types.Message
				require.NoError(t, json.Unmarshal(record, &envelope))
				record = append(envelope.Message, '\n')
			}
			if format == "jsonl" {
				require.NoError(t, os.WriteFile(path, record, 0600))
			} else {
				tree := filepath.Join(root, "tree")
				require.NoError(t, os.Mkdir(tree, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(tree, "candidates.jsonl"), record, 0600))
				require.NoError(t, os.WriteFile(filepath.Join(tree, "applied.json"), []byte(`{"integer":18446744073709551615}`), 0600))
				require.NoError(t, pack(ctx, tree, path, false))
			}
			original, e := os.ReadFile(path)
			require.NoError(t, e)
			spec := retentionCopySpec(t)
			evidence := filepath.Join(root, "evidence.sqlite")
			prepared, e := PrepareTextCopy(ctx, path, format, evidence, spec)
			require.NoError(t, e)
			require.True(t, prepared.ParityPassed)
			require.False(t, prepared.Verified)
			require.EqualValues(t, 1, prepared.TextOutputs)
			require.EqualValues(t, 1, prepared.NgramOutputs)
			untouched, e := os.ReadFile(path)
			require.NoError(t, e)
			require.Equal(t, original, untouched)
			_, e = RemoveTextCopy(ctx, path, format, evidence, spec, prepared, content.CopyGate{})
			require.Error(t, e)
			gate := content.CopyGate{CrawlID: spec.CrawlID, RunID: spec.RunID, Configuration: spec.Configuration, RecordParityComplete: true, Copies: []content.CopyProof{prepared}}
			done, e := RemoveTextCopy(ctx, path, format, evidence, spec, prepared, gate)
			require.NoError(t, e)
			require.True(t, done.Verified)
			require.Zero(t, done.TextOutputs)
			require.Zero(t, done.NgramOutputs)
			verified, e := PrepareTextCopy(ctx, path, format, filepath.Join(root, "verified.sqlite"), spec)
			require.NoError(t, e)
			require.True(t, verified.Verified)
			repeated, e := RemoveTextCopy(ctx, path, format, evidence, spec, prepared, gate)
			require.NoError(t, e)
			require.Equal(t, done.After, repeated.After)
			if format == "jsonl" {
				raw, e := os.ReadFile(path)
				require.NoError(t, e)
				require.Contains(t, string(raw), "Metadata")
				require.Contains(t, string(raw), "18446744073709551615")
				require.NotContains(t, string(raw), "ordinary synthetic body")
			}
		})
	}
}
func TestOfflineMetadataRefusesBodyFieldsAndAmbiguousOwnership(t *testing.T) {
	spec := retentionCopySpec(t)
	root := t.TempDir()
	path := filepath.Join(root, "metadata.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"features":{"text":"synthetic body"}}`), 0600))
	proof, e := PrepareTextCopy(context.Background(), path, "metadata", root+"/evidence.sqlite", spec)
	require.Error(t, e)
	require.NotZero(t, proof.Unknown)
	require.NoError(t, os.WriteFile(path, []byte(`{"features":{"ngram":null}}`), 0600))
	_, e = PrepareTextCopy(context.Background(), path, "metadata", root+"/evidence2.sqlite", spec)
	require.Error(t, e)
	spec.OwnerSource = "/unrelated/project"
	_, e = PrepareTextCopy(context.Background(), path, "jsonl", root+"/evidence3.sqlite", spec)
	require.Error(t, e)
}

func TestOfflineFrontierObsoletePayloadRequiresGatedRebuild(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "frontier")
	db, e := badger.Open(badger.DefaultOptions(path).WithLogger(&textAuditLogger{}).WithNumVersionsToKeep(10).WithValueThreshold(32).WithValueLogFileSize(1 << 20))
	require.NoError(t, e)
	require.NoError(t, db.Update(func(tx *badger.Txn) error {
		return tx.Set([]byte("meta/fixture"), []byte(`{"features":{"text":"obsolete synthetic body"}}`))
	}))
	require.NoError(t, db.Update(func(tx *badger.Txn) error {
		return tx.Set([]byte("meta/fixture"), []byte(`{"value":"retained metadata"}`))
	}))
	require.NoError(t, db.Close())
	spec := retentionCopySpec(t)
	evidence := filepath.Join(root, "proof.sqlite")
	prepared, e := PrepareTextCopy(ctx, path, "frontier", evidence, spec)
	require.NoError(t, e)
	require.True(t, prepared.ParityPassed)
	require.True(t, prepared.FrontierRebuildRequired)
	require.False(t, prepared.Verified)
	_, e = RemoveTextCopy(ctx, path, "frontier", evidence, spec, prepared, content.CopyGate{})
	require.Error(t, e)
	gate := content.CopyGate{CrawlID: spec.CrawlID, RunID: spec.RunID, Configuration: spec.Configuration, ShadowComplete: true, Baseline: strings.Repeat("b", 64), Evidence: strings.Repeat("b", 64), Copies: []content.CopyProof{prepared}}
	clean, e := RemoveTextCopy(ctx, path, "frontier", evidence, spec, prepared, gate)
	require.NoError(t, e)
	require.True(t, clean.Verified)
	require.False(t, clean.FrontierRebuildRequired)
	verified, e := PrepareTextCopy(ctx, path, "frontier", filepath.Join(root, "verified.sqlite"), spec)
	require.NoError(t, e)
	require.True(t, verified.Verified)
	db, e = badger.Open(badger.DefaultOptions(path).WithLogger(&textAuditLogger{}).WithReadOnly(true))
	require.NoError(t, e)
	defer db.Close()
	require.NoError(t, db.View(func(tx *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.AllVersions = true
		it := tx.NewIterator(opts)
		defer it.Close()
		n := 0
		for it.Rewind(); it.Valid(); it.Next() {
			n++
			require.NoError(t, it.Item().Value(func(raw []byte) error { require.NotContains(t, string(raw), "obsolete synthetic body"); return nil }))
		}
		require.Equal(t, 1, n)
		return nil
	}))
}

func TestOfflineMetadataRecognizesTypedFetchMetricsWithoutAllowingBodyCopies(t *testing.T) {
	for _, raw := range []string{
		`{"summary":{"fetch":{"totals":{"html":123},"rates":{"html":1.25},"latencies":{"body":{"count":12,"mean_ms":2.5,"p50_ms":2,"p95_ms":3,"max_ms":4}}}}}`,
		`{"totals":{"html":0}}`,
	} {
		require.NoError(t, inspectTextMetadata([]byte(raw), nil))
	}
	for _, raw := range []string{
		`{"features":{"html":123}}`,
		`{"totals":{"html":"synthetic body"}}`,
		`{"rates":{"html":["synthetic body"]}}`,
		`{"latencies":{"body":{"count":1,"mean_ms":"synthetic body","p50_ms":2,"p95_ms":3,"max_ms":4}}}`,
		`{"latencies":{"body":{"count":1,"mean_ms":2,"p50_ms":2,"p95_ms":3,"max_ms":4,"excerpt":"synthetic body"}}}`,
		`{"latencies":{"body":{"count":1}}}`,
		`{"body":{"count":1,"mean_ms":2,"p50_ms":2,"p95_ms":3,"max_ms":4}}`,
	} {
		require.Error(t, inspectTextMetadata([]byte(raw), nil))
	}
}

func TestOfflineCopyDoesNotReuseIncompatibleProtectionDecisions(t *testing.T) {
	spec := retentionCopySpec(t)
	old, e := protection.AssessmentSnapshot(spec.RulesVersion, spec.Rules)
	require.NoError(t, e)
	c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/"}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"text": "harmless synthetic indicator"}}
	c, e = content.Prepare(c, "delivery", spec.Repeated, old, false)
	require.NoError(t, e)
	var recorded protection.StoredAssessment
	require.NoError(t, json.Unmarshal(c.AnalysisEvidence.Protection, &recorded))
	require.Equal(t, "block", recorded.State)
	payload, e := json.Marshal(c)
	require.NoError(t, e)
	raw, e := json.Marshal(types.Message{ID: "delivery", MessageType: types.CompositeAnalysisType, Message: payload})
	require.NoError(t, e)
	root := t.TempDir()
	path := filepath.Join(root, "copy.jsonl")
	require.NoError(t, os.WriteFile(path, append(raw, '\n'), 0600))
	_, e = PrepareTextCopy(context.Background(), path, "jsonl", filepath.Join(root, "old-evidence.sqlite"), spec)
	require.Error(t, e)
	require.Contains(t, e.Error(), "requires workspace quarantine")
	spec.Rules = []protection.Rule{{ID: "changed", Enabled: true, Phrases: []string{"different harmless indicator"}}}
	current, e := protection.AssessmentSnapshot(spec.RulesVersion, spec.Rules)
	require.NoError(t, e)
	spec.RulesDigest = current.RulesDigest()
	proof, e := PrepareTextCopy(context.Background(), path, "jsonl", filepath.Join(root, "evidence.sqlite"), spec)
	require.NoError(t, e)
	require.True(t, proof.ParityPassed)
	require.True(t, proof.Verified)
	require.EqualValues(t, 1, proof.Unavailable)
	require.Zero(t, proof.TextOutputs)
	require.Zero(t, proof.NgramOutputs)
}
