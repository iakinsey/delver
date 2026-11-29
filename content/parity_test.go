package content

import (
	"encoding/json"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestHistoricalComparisonAndRemovalGate(t *testing.T) {
	p, err := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer p.Close()
	require.NoError(t, p.Update(p.Configuration().Revision, nil, []protection.Rule{{ID: "synthetic", Enabled: true, Phrases: []string{"harmless synthetic indicator"}}}))
	for _, text := range []string{strings.Repeat("apple banana ordinary page ", 20), "harmless synthetic indicator"} {
		c := fixture()
		c.Features["text"] = text
		payload, err := json.Marshal(c)
		require.NoError(t, err)
		raw, err := json.Marshal(types.Message{ID: "envelope-identity", MessageType: types.CompositeAnalysisType, Message: payload})
		require.NoError(t, err)
		proof, err := Compare(raw, repetition.Default(), p)
		require.NoError(t, err)
		require.True(t, proof.BodyAvailable)
		require.Equal(t, 2, proof.NgramOutputs)
		require.NotContains(t, string(mustJSON(t, proof)), text)
		cleaned, err := RemoveVerified(raw, proof, repetition.Default(), p)
		require.NoError(t, err)
		require.NotContains(t, string(cleaned), `"ngram"`)
		require.NotContains(t, string(cleaned), `"ngrams"`)
		var envelope types.Message
		require.NoError(t, Decode(cleaned, &envelope))
		require.Equal(t, "envelope-identity", envelope.ID)
		// A source edit and changed rule revision must invalidate the certificate.
		_, err = RemoveVerified(append(raw, ' '), proof, repetition.Default(), p)
		require.Error(t, err)
		next := repetition.Default()
		next.MaxTextKiB++
		_, err = RemoveVerified(raw, proof, next, p)
		require.Error(t, err)
	}
}
func TestHistoricalUnavailableCoverageAndUnknownRecords(t *testing.T) {
	p, err := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, err)
	defer p.Close()
	c := fixture()
	delete(c.Features, "text")
	payload, err := json.Marshal(c)
	require.NoError(t, err)
	raw, err := json.Marshal(types.Message{MessageType: types.CompositeAnalysisType, Message: payload})
	require.NoError(t, err)
	proof, err := Compare(raw, repetition.Default(), p)
	require.NoError(t, err)
	require.False(t, proof.BodyAvailable)
	require.Equal(t, "text_unavailable", proof.RepeatedReason)
	_, err = RemoveVerified(raw, proof, repetition.Default(), p)
	require.NoError(t, err)
	_, err = Compare([]byte(`{"message_type":"unknown"}`), repetition.Default(), p)
	require.Error(t, err)
}
func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	raw, e := json.Marshal(v)
	require.NoError(t, e)
	return raw
}

func TestAlreadyStrippedRecordsAndDeclaredCustomNgramsRoundTrip(t *testing.T) {
	p, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	original := fixture()
	original.Features["custom_plain_ngrams"] = [][]string{{"synthetic", "custom", "tokens"}}
	retained, e := Prepare(original, "analysis-delivery", repetition.Default(), p, true, "custom_plain_ngrams")
	require.NoError(t, e)
	// A later pipeline no longer needs that extractor: the saved declaration
	// still identifies its historical plaintext output.
	stripped, e := Prepare(retained, "analysis-delivery", repetition.Default(), p, false)
	require.NoError(t, e)
	require.NotContains(t, stripped.Features, "custom_plain_ngrams")
	m, e := types.NewMessage(stripped, types.CompositeAnalysisType)
	require.NoError(t, e)
	raw := mustJSON(t, m)
	proof, e := Compare(raw, repetition.Default(), p)
	require.NoError(t, e)
	cleaned, e := RemoveVerified(raw, proof, repetition.Default(), p)
	require.NoError(t, e)
	require.NoError(t, VerifyRemoved(cleaned, proof))
	var envelope types.Message
	require.NoError(t, Decode(cleaned, &envelope))
	require.Equal(t, m.ID, envelope.ID)
	require.Equal(t, "analysis-delivery", proof.DeliveryID)
	// Evidence cannot be used as a hidden plaintext output.
	var fields map[string]json.RawMessage
	require.NoError(t, Decode(m.Message, &fields))
	var evidence map[string]json.RawMessage
	require.NoError(t, Decode(fields["analysis_evidence"], &evidence))
	evidence["body"] = json.RawMessage(`"synthetic hidden body"`)
	fields["analysis_evidence"] = mustJSON(t, evidence)
	m.Message = mustJSON(t, fields)
	_, e = Message(m, repetition.Default(), p, false)
	require.Error(t, e)
}

func TestDeclaredBodyAliasCountedOnce(t *testing.T) {
	p, e := protection.AssessmentSnapshot(1, nil)
	require.NoError(t, e)
	c := fixture()
	c.Features["body"] = "synthetic declared output"
	raw, e := json.Marshal(c)
	require.NoError(t, e)
	record, e := json.Marshal(types.Message{ID: "fixture", MessageType: types.CompositeAnalysisType, Message: raw})
	require.NoError(t, e)
	proof, e := Compare(record, repetition.Default(), p, "body")
	require.NoError(t, e)
	require.Equal(t, 3, proof.TextOutputs)
	require.Equal(t, 2, proof.NgramOutputs)
	clean, e := RemoveVerified(record, proof, repetition.Default(), p, "body")
	require.NoError(t, e)
	require.NotContains(t, string(clean), "synthetic declared output")
}
