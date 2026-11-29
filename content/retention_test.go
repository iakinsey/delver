package content

import (
	"encoding/json"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func fixture() message.CompositeAnalysis {
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	return message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/page", RequestID: "delivery"}, EffectiveURI: "http://fixture.test/page", Success: true, HTTPCode: 200}, Features: map[string]interface{}{"title": "Fixture title", "text": strings.Repeat("apple banana cherry peach pear ordinary content ", 20), "url": features.URIs{"http://destination.test/"}, "adversarial": features.Adversarial{Structure: &trap.Observation{Signature: signature, Tokens: 64}}, "ngram": map[int][][]string{1: {{"apple"}}, 2: {{"apple", "banana"}}, 3: {{"apple", "banana", "cherry"}}}, "snippet": "Body excerpt", "ngrams": [][]string{{"apple", "banana"}}}}
}
func TestRetentionPreservesExactProfilesAndAllNgramSizesAreRemoved(t *testing.T) {
	p, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	settings := repetition.Default()
	original := fixture()
	links := []string{"http://destination.test/"}
	before, reason := repetition.Build(original, links, settings)
	require.Empty(t, reason)
	for _, retain := range []bool{false, true} {
		c, e := Prepare(original, "event", settings, p, retain)
		require.NoError(t, e)
		after, r := repetition.Build(c, links, settings)
		require.Empty(t, r)
		require.Equal(t, before, after)
		require.Equal(t, "Fixture title", c.Features["title"])
		if retain {
			require.Contains(t, c.Features, "text")
			require.Contains(t, c.Features, "ngram")
		} else {
			require.NotContains(t, c.Features, "text")
			require.NotContains(t, c.Features, "ngram")
			require.NotContains(t, c.Features, "ngrams")
			require.NotContains(t, c.Features, "snippet")
			require.Contains(t, original.Features, "text")
		}
		assessment, e := p.ReplayAssessment(c.EffectiveURI, c.AnalysisEvidence.Protection)
		require.NoError(t, e)
		require.Equal(t, "checked_negative", assessment.State)
	}
}
func TestEvidenceRuleAndLimitChangesAreUnavailableNotNegative(t *testing.T) {
	p, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	settings := repetition.Default()
	c, e := Prepare(fixture(), "event", settings, p, false)
	require.NoError(t, e)
	require.NoError(t, p.Update(p.Configuration().Revision, nil, []protection.Rule{{ID: "new", Enabled: true, Phrases: []string{"harmless indicator"}}}))
	_, e = p.ReplayAssessment(c.EffectiveURI, c.AnalysisEvidence.Protection)
	require.ErrorIs(t, e, protection.ErrEvidenceUnavailable)
	settings.MaxTextKiB++
	_, reason := repetition.Build(c, []string{"http://destination.test/"}, settings)
	require.Equal(t, "evidence_unavailable", reason)
}
func TestRemovalPreservesOpaqueIntegersAndEnvelopeAndLegacyIdentity(t *testing.T) {
	raw := []byte("{\"message_type\":\"composite_analysis\",\"opaque\":18446744073709551615,\"message\":{\"uri\":\"http://fixture.test/\",\"effective_uri\":\"http://fixture.test/\",\"opaque\":18446744073709551615,\"features\":{\"text\":\"Body content\",\"ngram\":{\"3\":[[\"body\",\"content\",\"fixture\"]]},\"opaque\":18446744073709551615}}}\n")
	// Use the actual public message-type value rather than assuming its spelling.
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &doc))
	doc["message_type"], _ = json.Marshal(types.CompositeAnalysisType)
	raw, _ = json.Marshal(doc)
	raw = append(raw, '\n')
	first, _, e := Record(raw, repetition.Default(), nil, false)
	require.NoError(t, e)
	require.NotContains(t, string(first), `Body content`)
	require.NotContains(t, string(first), `"ngram":`)
	require.Equal(t, 3, strings.Count(string(first), "18446744073709551615"))
	second, _, e := Record(first, repetition.Default(), nil, false)
	require.NoError(t, e)
	require.Equal(t, first, second)
}

func TestPreparedBoundaryValidatesEvidenceAndLateBodyCopies(t *testing.T) {
	p, e := protection.AssessmentSnapshot(1, nil)
	require.NoError(t, e)
	c, e := Prepare(fixture(), "delivery", repetition.Default(), p, false)
	require.NoError(t, e)
	raw, e := json.Marshal(c)
	require.NoError(t, e)
	original := types.Message{ID: "delivery", MessageType: types.CompositeAnalysisType, Message: raw}
	clean, e := Message(original, repetition.Default(), p, false)
	require.NoError(t, e)
	require.Equal(t, original, clean)
	for _, part := range []string{"header", "repeated", "protection"} {
		t.Run(part, func(t *testing.T) {
			var fields map[string]json.RawMessage
			require.NoError(t, Decode(raw, &fields))
			var header map[string]json.RawMessage
			require.NoError(t, Decode(fields["analysis_evidence"], &header))
			if part == "header" {
				header["unexpected"] = json.RawMessage(`true`)
			} else {
				var nested map[string]json.RawMessage
				require.NoError(t, Decode(header[part], &nested))
				nested["unexpected"] = json.RawMessage(`true`)
				header[part], e = json.Marshal(nested)
				require.NoError(t, e)
			}
			fields["analysis_evidence"], e = json.Marshal(header)
			require.NoError(t, e)
			edited := original
			edited.Message, e = json.Marshal(fields)
			require.NoError(t, e)
			_, e = Message(edited, repetition.Default(), p, false)
			require.Error(t, e)
		})
	}
	var fields map[string]json.RawMessage
	require.NoError(t, Decode(raw, &fields))
	fields["body"] = json.RawMessage(`"late synthetic body copy"`)
	edited := original
	edited.Message, e = json.Marshal(fields)
	require.NoError(t, e)
	cleaned, e := Message(edited, repetition.Default(), p, false)
	require.NoError(t, e)
	require.NotContains(t, string(cleaned.Message), "late synthetic body copy")
}

func TestCompactEnforcementMatchesFullRecordDecisions(t *testing.T) {
	for _, detected := range []bool{false, true} {
		t.Run(map[bool]string{false: "negative", true: "detected"}[detected], func(t *testing.T) {
			p, e := protection.Open(t.TempDir() + "/policy.sqlite")
			require.NoError(t, e)
			defer p.Close()
			require.NoError(t, p.Update(p.Configuration().Revision, nil, []protection.Rule{{ID: "synthetic", Enabled: true, Phrases: []string{"harmless synthetic indicator"}}}))
			c := fixture()
			c.EffectiveURI = "http://redirected.test/page"
			if detected {
				c.Features["text"] = "harmless synthetic indicator"
			}
			c, e = Prepare(c, "delivery", repetition.Default(), p, false)
			require.NoError(t, e)
			raw, e := json.Marshal(c)
			require.NoError(t, e)
			m := types.Message{MessageType: types.CompositeAnalysisType, Message: raw}
			full := Enforce(c, p, "crawl", "run", 0)
			compact := EnforceMessage(m, p, "crawl", "run", 0)
			if detected {
				require.ErrorIs(t, full, protection.ErrBlocked)
				require.ErrorIs(t, compact, protection.ErrBlocked)
				require.Len(t, p.Incidents(), 1)
			} else {
				require.NoError(t, full)
				require.NoError(t, compact)
				require.Empty(t, p.Incidents())
			}
			require.Equal(t, raw, []byte(m.Message))
			require.NoError(t, p.Update(p.Configuration().Revision, nil, []protection.Rule{{ID: "changed", Enabled: true, Phrases: []string{"different harmless indicator"}}}))
			require.NoError(t, Enforce(c, p, "crawl", "run", 0))
			require.NoError(t, EnforceMessage(m, p, "crawl", "run", 0))
			m.Message = []byte(`{"analysis_evidence":`)
			require.Error(t, EnforceMessage(m, p, "crawl", "run", 0))
		})
	}
}

func TestCompactEnforcementPreservesReviewAndUnavailableCoverage(t *testing.T) {
	p, e := protection.Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	rule := protection.Rule{ID: "context-fixture", Enabled: true, Mode: "context", Version: 2, Groups: [][]string{{"juniorfixture"}, {"intimatefixture"}, {"catalogfixture"}}, WindowTokens: 32, Exclusions: []string{"prevention"}}
	require.NoError(t, p.Update(p.Configuration().Revision, nil, []protection.Rule{rule}))
	for _, available := range []bool{true, false} {
		c := fixture()
		c.Features["text"] = "prevention juniorfixture intimatefixture catalogfixture"
		if !available {
			delete(c.Features, "text")
		}
		c, e = Prepare(c, "delivery", repetition.Default(), p, false)
		require.NoError(t, e)
		raw, e := json.Marshal(c)
		require.NoError(t, e)
		m := types.Message{MessageType: types.CompositeAnalysisType, Message: raw}
		require.NoError(t, Enforce(c, p, "crawl", "run", 0))
		require.NoError(t, EnforceMessage(m, p, "crawl", "run", 0))
		require.NoError(t, p.Check(c.URI))
	}
	require.Len(t, p.Incidents(), 1)
	require.Equal(t, "review", p.Incidents()[0].Kind)
}
