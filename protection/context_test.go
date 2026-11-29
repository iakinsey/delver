package protection

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"io"
	"strings"
	"testing"
)

func fixtureContext() Rule {
	return Rule{ID: "context-fixture", Name: "Synthetic context", Enabled: true, Mode: "context", Version: 2, Groups: [][]string{{"juniorfixture"}, {"intimatefixture"}, {"catalogfixture"}}, WindowTokens: 32, Exclusions: []string{"prevention", "medical", "report", "not"}}
}
func fixturePolicy(t *testing.T) *Policy {
	t.Helper()
	p, e := Open(t.TempDir() + "/p.sqlite")
	require.NoError(t, e)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	require.NoError(t, p.Update(p.Snapshot().Revision, nil, []Rule{fixtureContext()}))
	return p
}
func TestContextFixturesAndSeparateSources(t *testing.T) {
	positives := []string{"juniorfixture intimatefixture catalogfixture", "ＪＵＮＩＯＲＦＩＸＴＵＲＥ intimatefixture catalogfixture", "juniorfixture <b>intimatefixture</b> catalogfixture", "juniorfixture&nbsp;intimatefixture catalogfixture", "junior\u200bfixture intimatefixture catalogfixture"}
	for _, body := range positives {
		t.Run(body, func(t *testing.T) {
			p := fixturePolicy(t)
			a := p.Assess("http://fixture.invalid/", []byte(body), "")
			require.Equal(t, "block", a.Disposition)
			require.Equal(t, 2, a.RuleVersion)
			require.Empty(t, p.Incidents())
			require.ErrorIs(t, p.Inspect("http://fixture.invalid/", []byte(body), "crawl", "run", 0), ErrBlocked)
			require.Equal(t, "2", p.Incidents()[0].SourceVersion)
		})
	}
	for _, body := range []string{"juniorfixture neutral catalogfixture", "cp intimatefixture catalogfixture", "CPAN intimatefixture catalogfixture", "juniorfixture " + strings.Repeat("neutral ", 40) + "intimatefixture catalogfixture", "<title>juniorfixture</title><p>intimatefixture catalogfixture</p>", "<script>juniorfixture intimatefixture catalogfixture</script>"} {
		p := fixturePolicy(t)
		require.Empty(t, p.Assess("http://fixture.invalid/", []byte(body), "").Disposition, body)
	}
	p := fixturePolicy(t)
	require.Empty(t, p.Assess("http://fixture.invalid/juniorfixture", []byte("intimatefixture catalogfixture"), "").Disposition)
}
func TestContextReviewIsMetadataOnlyAndDoesNotBlock(t *testing.T) {
	for _, word := range []string{"prevention", "medical", "report", "not"} {
		p := fixturePolicy(t)
		body := []byte(word + " juniorfixture intimatefixture catalogfixture")
		require.NoError(t, p.Inspect("http://fixture.invalid/", body, "crawl", "run", 0))
		require.NoError(t, p.Check("http://fixture.invalid/"))
		i := p.Incidents()
		require.Len(t, i, 1)
		require.Equal(t, "review", i[0].Kind)
		require.Equal(t, "review", i[0].State)
		require.False(t, p.HasUnfinished())
		raw, e := json.Marshal(i)
		require.NoError(t, e)
		require.NotContains(t, string(raw), "juniorfixture")
		require.NoError(t, p.Inspect("http://fixture.invalid/", body, "crawl", "run", 0))
		require.Len(t, p.Incidents(), 1)
	}
}
func TestContextAllByteSplitsAndFinalInspection(t *testing.T) {
	for _, body := range []string{"juniorfixture intimatefixture catalogfixture", "juniorfixture&nbsp;<b>intimatefixture</b> catalogfixture", "juniorfixture intimatefixture catalogfixture prevention"} {
		for split := 0; split <= len(body); split++ {
			p := fixturePolicy(t)
			r := p.InspectReader(context.Background(), nil, "http://fixture.invalid/", "crawl", "run", 0)
			require.NoError(t, r.InspectChunk([]byte(body[:split])))
			require.NoError(t, r.InspectChunk([]byte(body[split:])))
			e := r.Finish()
			if strings.Contains(body, "prevention") {
				require.NoError(t, e)
				require.NoError(t, p.Check("http://fixture.invalid/"))
			} else {
				require.ErrorIs(t, e, ErrBlocked)
			}
			r.Close()
		}
	}
}
func TestContextReaderEOFAndLongBoundaries(t *testing.T) {
	p := fixturePolicy(t)
	body := strings.Repeat("neutral ", 10000) + "juniorfixture intimatefixture catalogfixture"
	r := p.InspectReader(context.Background(), strings.NewReader(body), "http://fixture.invalid/", "crawl", "run", 0)
	_, e := io.Copy(io.Discard, r)
	require.ErrorIs(t, e, ErrBlocked)
	r.Close()
}
func TestStarterMigrationAndVersionFence(t *testing.T) {
	for _, custom := range []bool{false, true} {
		path := t.TempDir() + "/policy.sqlite"
		p, e := Open(path)
		require.NoError(t, e)
		require.NoError(t, p.Close())
		db, e := sql.Open("sqlite3", path)
		require.NoError(t, e)
		rules := legacyRules()
		if custom {
			rules[0].Enabled = false
		}
		raw, e := json.Marshal(map[string]interface{}{"revision": 7, "inspection_memory_mib": 256, "rules": rules})
		require.NoError(t, e)
		_, e = db.Exec("DELETE FROM metadata WHERE kind='rule_schema'")
		require.NoError(t, e)
		_, e = db.Exec("UPDATE metadata SET value=? WHERE kind='settings'", string(raw))
		require.NoError(t, e)
		require.NoError(t, db.Close())
		p, e = Open(path)
		require.NoError(t, e)
		s := p.Snapshot()
		if custom {
			require.Len(t, s.Rules, 2)
			require.EqualValues(t, 7, s.Revision)
			require.False(t, s.Rules[0].Enabled)
		} else {
			require.Len(t, s.Rules, 3)
			require.EqualValues(t, 8, s.Revision)
			require.Equal(t, 2, s.RulesVersion)
		}
		require.NoError(t, p.Close())
		p, e = Open(path)
		require.NoError(t, e)
		require.Equal(t, s.Revision, p.Snapshot().Revision)
		require.NoError(t, p.Close())
	}
}
func TestContextValidationAndImmutableSettings(t *testing.T) {
	p := fixturePolicy(t)
	r := fixtureContext()
	r.Groups[0] = []string{"cp"}
	require.Error(t, p.Update(p.Snapshot().Revision, nil, []Rule{r}))
	r = fixtureContext()
	r.WindowTokens = 129
	require.Error(t, p.Update(p.Snapshot().Revision, nil, []Rule{r}))
	s := p.Snapshot()
	s.Rules[0].Groups[0][0] = "mutated"
	require.Equal(t, "juniorfixture", p.Configuration().Rules[0].Groups[0][0])
}

func TestContextConservativeBenignCorpusAndLookahead(t *testing.T) {
	for _, contextWord := range []string{"reporting", "prevention", "medical", "educational", "not", "police"} {
		p := fixturePolicy(t)
		rule := fixtureContext()
		rule.Exclusions = append(rule.Exclusions, contextWord)
		require.NoError(t, p.Update(p.Configuration().Revision, nil, []Rule{rule}))
		for _, body := range []string{contextWord + " " + strings.Repeat("neutral ", 20) + "juniorfixture intimatefixture catalogfixture", "juniorfixture intimatefixture catalogfixture " + strings.Repeat("neutral ", 20) + contextWord} {
			require.NotEqual(t, "block", p.Assess("http://fixture.invalid/", []byte(body), "").Disposition)
		}
	}
	for _, window := range []int{4, 32, 128} {
		p := fixturePolicy(t)
		rule := fixtureContext()
		rule.WindowTokens = window
		require.NoError(t, p.Update(p.Configuration().Revision, nil, []Rule{rule}))
		body := strings.Repeat("neutral ", 700) + "juniorfixture intimatefixture catalogfixture"
		require.Equal(t, "block", p.Assess("http://fixture.invalid/", []byte(body), "").Disposition)
	}
}

func TestCleanupFailureIsVisibleRatherThanIndefiniteMaintenanceWait(t *testing.T) {
	p := fixturePolicy(t)
	i, e := p.Trigger("http://fixture.invalid/", "context-fixture", "crawl", "run", 0)
	require.ErrorIs(t, e, ErrBlocked)
	require.NoError(t, p.CleanupFailure())
	i.State = "failed"
	i.Error = "synthetic storage unavailable"
	require.NoError(t, p.SetIncident(i))
	require.Error(t, p.CleanupFailure())
	i.State = "pending"
	require.NoError(t, p.SetIncident(i))
	require.NoError(t, p.CleanupFailure())
}

func TestStarterPhrasesInBenignContextsCreateReviewWithoutQuarantine(t *testing.T) {
	for _, rule := range DefaultRules()[:2] {
		for _, word := range []string{"prevention", "reporting", "medical", "educational", "not", "police"} {
			for _, body := range []string{word + " " + strings.Repeat("neutral ", 20) + rule.Phrases[0], rule.Phrases[0] + " " + strings.Repeat("neutral ", 20) + word} {
				p, e := Open(t.TempDir() + "/policy.sqlite")
				require.NoError(t, e)
				a := p.Assess("http://benign.invalid/", []byte(body), "")
				require.Equal(t, "review", a.Disposition)
				require.NoError(t, p.Inspect("http://benign.invalid/", []byte(body), "crawl", "run", 0))
				require.NoError(t, p.Check("http://benign.invalid/"))
				require.Len(t, p.Incidents(), 1)
				require.Equal(t, "review", p.Incidents()[0].Kind)
				require.NoError(t, p.Close())
			}
		}
	}
}
func TestOptionalPhraseExclusionsRespectSourcesAndStreaming(t *testing.T) {
	phrase := "synthetic restricted marker"
	p, e := Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	r := Rule{ID: "synthetic", Enabled: true, Phrases: []string{phrase}, Exclusions: []string{"prevention"}, WindowTokens: 32}
	require.NoError(t, p.Update(p.Configuration().Revision, nil, []Rule{r}))
	require.Equal(t, "block", p.Assess("http://fixture.invalid/synthetic%20restricted%20marker", []byte("prevention"), "").Disposition)
	require.Equal(t, "block", p.Assess("http://fixture.invalid/", []byte(phrase), "prevention").Disposition)
	for split := 0; split < len(phrase); split++ {
		raw := phrase + " prevention"
		reader := p.InspectReader(context.Background(), nil, "http://fixture.invalid/", "crawl", "run", 0)
		require.NoError(t, reader.InspectChunk([]byte(raw[:split])))
		require.NoError(t, reader.InspectChunk([]byte(raw[split:])))
		require.NoError(t, reader.Finish())
		reader.Close()
	}
	require.NoError(t, p.Check("http://fixture.invalid/"))
	require.Len(t, p.Incidents(), 1)
}

func TestStreamingReviewSurvivesInspectionWindowEviction(t *testing.T) {
	p, e := Open(t.TempDir() + "/policy.sqlite")
	require.NoError(t, e)
	defer p.Close()
	rule := Rule{ID: "review-fixture", Enabled: true, Mode: "context", Version: 2, Groups: [][]string{{"juniorfixture"}, {"intimatefixture"}, {"catalogfixture"}}, WindowTokens: 32, Exclusions: []string{"prevention"}}
	require.NoError(t, p.Update(p.Configuration().Revision, nil, []Rule{rule}))
	body := "prevention juniorfixture intimatefixture catalogfixture " + strings.Repeat("ordinary ", 20000)
	r := p.InspectReader(context.Background(), strings.NewReader(body), "http://synthetic.test/", "crawl", "run", 0)
	_, e = io.Copy(io.Discard, r)
	require.NoError(t, e)
	require.NoError(t, r.Close())
	require.NoError(t, p.Check("http://synthetic.test/"))
	snapshot := p.PublicSnapshot()
	require.Len(t, snapshot.Incidents, 1)
	require.Equal(t, "review", snapshot.Incidents[0].Kind)
}
