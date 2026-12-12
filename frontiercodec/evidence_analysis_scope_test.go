package frontiercodec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func TestCompactAnalysisTextRetentionParityAndReplay(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	analyzer.Clock = func() time.Time { return time.Unix(1800000000, 0) }
	states := []codecScopeReader{}
	for _, retain := range []bool{true, false} {
		reader := codecScopeReader{}
		sourceID := int64(9007199254740993)
		callbacks := EvidenceCallbacks{AllocateSourceID: func(string, string) (int64, error) { sourceID++; return sourceID, nil }, MarkRouting: func() error { return nil }, Project: func(repetition.Update) error { return nil }}
		for step := 0; step < 3; step++ {
			uri := fmt.Sprintf("https://site-%d.test/", step)
			signature := make(trap.HashVector, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			o := trap.Observation{URI: uri, Site: fmt.Sprintf("site-%d.test", step), Signature: signature, Tokens: 20}
			c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: int64(step + 1)}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", "ngram": []string{"harmless synthetic material"}, features.UrlField: features.URIs{"https://destination.test/page"}, features.AdversarialField: features.Adversarial{Structure: &o}}}
			links := features.URIs{"https://destination.test/page"}
			id := fmt.Sprintf("delivery-%d", step)
			c, err = content.Prepare(c, id, settings, nil, retain)
			if err != nil {
				t.Fatal(err)
			}
			input, err := PrepareCompactAnalysisInput(ctx, analyzer, nil, id, c, links, true)
			if err != nil {
				t.Fatal(err)
			}
			originalText, hadText := c.Features[features.TextField]
			c.Features[features.TextField] = "Changed caller data after preparation."
			refs := input.References()
			refs[0] = "https://unrelated.test/"
			prepared, err := input.Prepare(ctx, reader, callbacks)
			if hadText {
				c.Features[features.TextField] = originalText
			} else {
				delete(c.Features, features.TextField)
			}
			if err != nil || !prepared.Changed || prepared.GatewayBlocked {
				t.Fatal(step, prepared, err)
			}
			if step == 2 {
				refs := map[string]bool{}
				for _, ref := range prepared.References {
					refs[ref] = true
				}
				for site := 0; site < 3; site++ {
					if !refs[fmt.Sprintf("https://site-%d.test/", site)] {
						t.Fatal("family member omitted from commit protection guards", site)
					}
				}
			}
			// This helper has no storage owner: nothing is visible until its
			// caller includes these private mutations in a durable operation.
			for _, row := range prepared.Mutations {
				if bytes.Contains(row.Value, []byte("harmless synthetic material")) || bytes.Contains(row.Value, []byte(`"ngram"`)) {
					t.Fatal("prepared evidence retained plaintext")
				}
				if row.Delete {
					delete(reader, string(row.Key))
				} else {
					reader[string(row.Key)] = bytes.Clone(row.Value)
				}
			}
			replay, err := PrepareCompactAnalysis(ctx, reader, analyzer, nil, id, c, links, true, callbacks)
			if err != nil || replay.Changed || len(replay.Mutations) != 0 {
				t.Fatal("replay changed evidence", replay, err)
			}
			changed := c
			changed.Timestamp++
			if _, err := PrepareCompactAnalysis(ctx, reader, analyzer, nil, id, changed, links, true, callbacks); err == nil {
				t.Fatal("changed replay accepted")
			}
		}
		// Payload digests intentionally differ with retention; classification
		// records and compact family bytes must otherwise be identical.
		for key := range reader {
			if strings.HasPrefix(key, "trap/evidence-receipt/") {
				delete(reader, key)
			}
		}
		states = append(states, reader)
	}
	if !reflect.DeepEqual(states[0], states[1]) {
		t.Fatal("retention changed compact classification state")
	}
	read := newEvidenceTransaction(ctx, evidenceCodecReader{states[1]}, "verify")
	read.frames = true
	var site repetition.SiteState
	if err := read.Read("repeated/site/site-2.test", &site); err != nil || site.Family == "" {
		t.Fatal("no family", site, err)
	}
	var family repetition.FamilyState
	if err := read.Read("repeated/family/"+site.Family, &family); err != nil || !family.Confirmed || family.SupportSites != 3 {
		t.Fatal("family did not confirm across independent sites", family.SupportSites, err)
	}
}

func TestCompactAnalysisRejectsProtectionChangesBeforeCommit(t *testing.T) {
	policy := checkedPolicy(t)
	settings := repetition.Default()
	settings.Mode = "off"
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://late-policy.test/"}}}
	prepared, err := PrepareCompactAnalysis(context.Background(), codecScopeReader{}, analyzer, policy, "guard", analysis, nil, true, EvidenceCallbacks{})
	if err != nil || prepared.Revalidate == nil {
		t.Fatal(err)
	}
	input, err := PrepareCompactAnalysisInput(context.Background(), analyzer, policy, "reader-check", analysis, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := input.Prepare(context.Background(), nil, EvidenceCallbacks{}); err == nil {
		t.Fatal("missing pinned reader accepted")
	}
	if _, err := (CompactAnalysisInput{}).Prepare(context.Background(), codecScopeReader{}, EvidenceCallbacks{}); err == nil {
		t.Fatal("missing prepared input accepted")
	}
	if _, err := policy.Trigger(analysis.URI, "synthetic", "crawl", "run", 0); err != nil && !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err := prepared.Revalidate(); !errors.Is(err, protection.ErrChanged) {
		t.Fatal("stale preparation remained valid", err)
	}
	blocked, err := PrepareCompactAnalysis(context.Background(), codecScopeReader{}, analyzer, policy, "blocked", analysis, nil, true, EvidenceCallbacks{})
	if !errors.Is(err, protection.ErrBlocked) || len(blocked.Mutations) != 0 {
		t.Fatal("blocked input returned mutations", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	analysis.URI = "http://allowed.test/"
	cancelled, err := PrepareCompactAnalysis(ctx, codecScopeReader{}, analyzer, policy, "cancelled", analysis, nil, true, EvidenceCallbacks{})
	if !errors.Is(err, context.Canceled) || len(cancelled.Mutations) != 0 {
		t.Fatal("cancelled input returned mutations", err)
	}
}

func TestCompactAnalysisTrapEvidenceMatchesExistingReducer(t *testing.T) {
	ctx := context.Background()
	settings, repeated := trap.Default(), repetition.Default()
	repeated.Mode = "off"
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &repeated, Traps: &settings})
	if err != nil {
		t.Fatal(err)
	}
	analyzer.TrapClock = func() time.Time { return time.Unix(1800000000, 0) }
	signature := make(trap.HashVector, 64)
	for i := range signature {
		signature[i] = uint64(i + 1)
	}
	raw, _ := json.Marshal(signature)
	digest := sha256.Sum256(raw)
	key := fmt.Sprintf("trap/family/%x", digest[:12])
	expected := trap.Family{ID: fmt.Sprintf("%x", digest[:12]), Signature: signature}
	reader := codecScopeReader{}
	var last message.CompositeAnalysis
	expectedBlocked := map[string]bool{}
	for step := 0; step < 36; step++ {
		host := fmt.Sprintf("network-%d.test", step%3)
		uri := fmt.Sprintf("https://%s/page/%d", host, step)
		o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20, Links: 16, Patterns: trap.HashVector{1, 2, 3}, Targets: trap.HashVector{uint64(step*3 + 7), uint64(step*3 + 8), uint64(step*3 + 9)}, Destinations: []string{"destination.test"}, CrossSiteLinks: 1}
		if !expectedBlocked[host] {
			advance := trap.AdvanceFamily(expected, o, &settings)
			expected = advance.Family
			if len(advance.Eligible) >= 3 {
				for site := range advance.Eligible {
					expectedBlocked[site] = true
				}
			}
		}
		analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: int64(step + 1)}, Features: map[string]interface{}{features.AdversarialField: features.Adversarial{Structure: &o}}}
		last = analysis
		prepared, err := PrepareCompactAnalysis(ctx, reader, analyzer, nil, fmt.Sprint(step), analysis, features.URIs{"https://a.test/", "https://b.test/"}, false, EvidenceCallbacks{})
		if err != nil {
			t.Fatal(step, err)
		}
		for _, row := range prepared.Mutations {
			if row.Delete {
				delete(reader, string(row.Key))
			} else {
				reader[string(row.Key)] = bytes.Clone(row.Value)
			}
		}
		stored, _, err := (FamilyParts{evidenceCodecReader{reader}}).Load(ctx, key)
		if err != nil {
			t.Fatal(step, err)
		}
		var actual trap.Family
		if err := json.Unmarshal(stored, &actual); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(expected, actual) {
			t.Fatal("compact trap evidence changed reducer state", step)
		}
		for i := 0; i < 3; i++ {
			site := fmt.Sprintf("network-%d.test", i)
			_, blocked := reader["trap/blocked/"+site]
			if blocked != expectedBlocked[site] {
				t.Fatal("trap exclusion timing changed", step, site, blocked)
			}
		}
	}
	decisions := 0
	for key := range reader {
		if strings.HasPrefix(key, "trap/blocked/") {
			decisions++
		}
	}
	if decisions != 3 {
		t.Fatal("controlled repeated-link network did not exclude three sites", decisions)
	}
	replay, err := PrepareCompactAnalysis(ctx, reader, analyzer, nil, "35", last, features.URIs{"https://a.test/", "https://b.test/"}, false, EvidenceCallbacks{})
	if err != nil || replay.GatewayBlocked || !reflect.DeepEqual(replay.ExcludedSites, []string{"network-2.test"}) || replay.Changed {
		t.Fatal("replay lost current trap exclusion", replay.ExcludedSites, err)
	}
	reader["trap/allow/network-2.test"] = []byte("true")
	replay, err = PrepareCompactAnalysis(ctx, reader, analyzer, nil, "35", last, features.URIs{"https://a.test/", "https://b.test/"}, false, EvidenceCallbacks{})
	if err != nil || len(replay.ExcludedSites) != 0 || replay.Changed || len(replay.Mutations) != 0 {
		t.Fatal("explicit restoration was overridden by an old receipt", replay.ExcludedSites, err)
	}
}

func TestCompactFamilyRecreationCountsRetainedSiteWindows(t *testing.T) {
	ctx := context.Background()
	settings := repetition.Default()
	analyzer, err := frontier.NewEvidenceAnalyzer(frontier.StoreParams{RepeatedPages: &settings})
	if err != nil {
		t.Fatal(err)
	}
	analyzer.Clock = func() time.Time { return time.Unix(1800000000, 0) }
	reader := codecScopeReader{}
	id := int64(9007199254740993)
	callbacks := EvidenceCallbacks{AllocateSourceID: func(string, string) (int64, error) { id++; return id, nil }, MarkRouting: func() error { return nil }, Project: func(repetition.Update) error { return nil }}
	apply := func(rows []Mutation) {
		for _, row := range rows {
			if row.Delete {
				delete(reader, string(row.Key))
			} else {
				reader[string(row.Key)] = bytes.Clone(row.Value)
			}
		}
	}
	familyKey := ""
	removedGeneration := ""
	for generation := 0; generation < 2; generation++ {
		for step := 0; step < 3; step++ {
			uri, host := fmt.Sprintf("https://member-%d.test/", step), fmt.Sprintf("member-%d.test", step)
			signature := make(trap.HashVector, 64)
			for i := range signature {
				signature[i] = uint64(i + 1)
			}
			o := trap.Observation{URI: uri, Site: host, Signature: signature, Tokens: 20}
			links := features.URIs{"https://destination.test/page"}
			analysis := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200, Timestamp: int64(generation*10 + step + 1)}, Features: map[string]interface{}{features.TextField: "harmless synthetic material covering astronomy literature music engineering history", features.UrlField: links, features.AdversarialField: features.Adversarial{Structure: &o}}}
			prepared, err := PrepareCompactAnalysis(ctx, reader, analyzer, nil, fmt.Sprintf("%d/%d", generation, step), analysis, links, true, callbacks)
			if err != nil {
				t.Fatal(err)
			}
			apply(prepared.Mutations)
		}
		tx := newEvidenceTransaction(ctx, evidenceCodecReader{reader}, "inspect")
		tx.frames = true
		var site repetition.SiteState
		if err := tx.Read("repeated/site/member-2.test", &site); err != nil {
			t.Fatal(err)
		}
		familyKey = "repeated/family/" + site.Family
		var family repetition.FamilyState
		if err := tx.Read(familyKey, &family); err != nil || family.Sites != 3 || family.SupportSites != 3 || !family.Confirmed {
			t.Fatal("recreated family lost membership counts", generation, family.Sites, family.SupportSites, err)
		}
		if generation == 0 {
			head, err := (FamilyParts{evidenceCodecReader{reader}}).header(ctx, familyPrefix(familyKey))
			if err != nil {
				t.Fatal(err)
			}
			removedGeneration = head.Digest
			target, err := PrepareCompactFamilyRemovalTarget(ctx, reader, familyKey, head.Digest, nil)
			if err != nil {
				t.Fatal(err)
			}
			apply(target.Mutations)
			for {
				pass, err := PrepareCompactFamilyRemovalPass(ctx, reader, target.JobKey)
				if err != nil {
					t.Fatal(err)
				}
				apply(pass.Mutations)
				if pass.Complete {
					break
				}
			}
			if _, err := reader.Get(ctx, []byte("repeated/site/member-0.test")); err != nil {
				t.Fatal("cleanup removed unrelated site window", err)
			}
		} else {
			stale, err := PrepareCompactFamilyRemovalTarget(ctx, reader, familyKey, removedGeneration, nil)
			if !errors.Is(err, ErrReadChanged) || len(stale.Mutations) != 0 {
				t.Fatal("old cleanup target could remove a recreated family", err)
			}
		}
	}
}
