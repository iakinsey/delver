package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"path/filepath"
	"strings"
	"testing"
)

func TestPatternAndSurveyCleanupCannotResurrectBlockedSite(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	if e = s.setSurveyMode(ctx, true, surveySettingsEpoch(&settings)); e != nil {
		t.Fatal(e)
	}
	var blocked trap.PageEvidence
	for _, canonical := range []string{"blocked.test", "allowed.test"} {
		p, e := trap.BuildPageEvidence("https://"+canonical+"/page/1", "", trap.Digest("harmless"), trap.HashVector{1, 2, 3}, nil, true)
		if e != nil {
			t.Fatal(e)
		}
		f, e := s.observePattern(ctx, canonical, 1, p, settings)
		if e != nil {
			t.Fatal(e)
		}
		w := Work{URL: p.URI, Site: canonical, Origin: f.Origin, RequestID: canonical}
		if ok, e := s.reserveSiteSurvey(ctx, w, f, settings.Survey.Effective()); e != nil || !ok {
			t.Fatal(ok, e)
		}
		if e = s.stopSurveyPattern(ctx, canonical, f, settings.Survey.Effective(), "controlled_budget"); e != nil {
			t.Fatal(e)
		}
		if canonical == "blocked.test" {
			blocked = p
		}
	}
	cursor, _ := json.Marshal(patternReconcileState{Epoch: "synthetic", After: []byte("trap/pattern/blocked.test/finding")})
	if e = s.submit(ctx, spineRequest{apply: func(v *spineView, b *pebble.Batch) error {
		return preparedURLSet(v, b, spineEvidenceKey([]byte("trap/pattern-reconcile")), cursor)
	}}).err; e != nil {
		t.Fatal(e)
	}
	if _, e = policy.Trigger(blocked.URI, "synthetic", "crawl", "run", 0); e != nil && !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	match := func(raw string) bool { return strings.Contains(raw, "blocked.test") }
	if e = s.CleanupCompactEvidence(ctx, match, true); e != nil {
		t.Fatal(e)
	}
	if e = s.CleanupCompactEvidence(ctx, match, false); e != nil {
		t.Fatal(e)
	}
	if _, e = s.observePattern(ctx, "late", 2, blocked, settings); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal("late observation recreated blocked metadata", e)
	}
	v, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer v.reader.release()
	if raw, e := s.preparedURLValue(v, spineEvidenceKey([]byte("trap/pattern-reconcile"))); e != nil || len(raw) != 0 {
		t.Fatal("cleanup retained an encoded blocked seek cursor", e)
	}
	allowed, e := s.preparedURLValue(v, patternFindingKey("allowed.test", trap.FindingID("https://allowed.test", "/page/{number}")))
	if e != nil || len(allowed) == 0 {
		t.Fatal("cleanup removed unrelated detector state", e)
	}
	if activeSurveyHold(*v, "https://blocked.test", "/page/{number}") {
		t.Fatal("purge left a derived survey hold")
	}
}
