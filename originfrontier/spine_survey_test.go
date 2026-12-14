package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cockroachdb/pebble/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestNativeSurveyReservationAtomicReplayRestart(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	path := filepath.Join(t.TempDir(), "survey")
	open := func() *SpineStore {
		s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	defer func() { s.Close() }()
	settings := trap.Default()
	settings.Survey = trap.SurveySettings{PatternBudget: 1, SiteBudget: 1, FamilyBudget: 1, FamilySites: 1, ExplorationPercent: 30, NoNewEvidence: 10}
	epoch := surveySettingsEpoch(&settings)
	if e := s.setSurveyMode(ctx, true, epoch); e != nil {
		t.Fatal(e)
	}
	f := trap.Finding{ID: trap.FindingID("https://site.test", "/page/{number}"), Pattern: "/page/{number}"}
	w := Work{URL: "https://site.test/page/1", Site: "site.test", Origin: "https://site.test", RequestID: "delivery-one"}
	for i := 0; i < 3; i++ {
		ok, e := s.reserveSiteSurvey(ctx, w, f, settings.Survey)
		if e != nil || !ok {
			t.Fatal("reservation replay", ok, e)
		}
	}
	s.Close()
	s = open()
	// Queue preparation restores the configured mode and epoch after opening.
	if e := s.setSurveyMode(ctx, true, epoch); e != nil {
		t.Fatal(e)
	}
	ok, e := s.reserveSiteSurvey(ctx, w, f, settings.Survey)
	if e != nil || !ok {
		t.Fatal("reservation restart", ok, e)
	}
	other := w
	other.RequestID = "delivery-two"
	other.URL = "https://site.test/other/1"
	f.ID = trap.FindingID(w.Origin, "/other/{number}")
	f.Pattern = "/other/{number}"
	ok, e = s.reserveSiteSurvey(ctx, other, f, settings.Survey)
	if e != nil || ok {
		t.Fatal("site ceiling", ok, e)
	}
	v, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer v.reader.release()
	state, e := readSurveyScope(s, v, surveyKey(epoch, "site", w.Site))
	if e != nil || state.Budget.Used != 1 || len(state.Budget.Outstanding) != 1 {
		t.Fatal(state, e)
	}
	state, e = readSurveyScope(s, v, surveyKey(epoch, "pattern", w.Site+"/"+f.ID))
	if e != nil || state.Budget.Used != 0 {
		t.Fatal("failed reservation leaked pattern credit", state, e)
	}
}

func TestNativeSurveyMaximumSettingsFitRecordBudget(t *testing.T) {
	state := surveyScope{}
	for i := 0; i < trap.MaximumSurveyBudget; i++ {
		id := trap.Digest(string(rune(i)))
		var e error
		state.Budget, _, e = state.Budget.Reserve(id, trap.MaximumSurveyBudget)
		if e != nil {
			t.Fatal(e)
		}
	}
	for i := 0; i < trap.MaximumSurveyFamilySites; i++ {
		member := trap.Digest(string(rune(i))) + "." + strings.Repeat("x", 63) + "." + strings.Repeat("y", 63) + "." + strings.Repeat("z", 52) + ".test"
		state.Members = append(state.Members, member)
		if state.MemberCounts == nil {
			state.MemberCounts = map[string]int{}
		}
		state.MemberCounts[member] = trap.MaximumSurveyBudget
	}
	raw, e := json.Marshal(state)
	if e != nil || len(raw) > 512<<10 {
		t.Fatal("accepted settings exceed transaction record limit", len(raw), e)
	}
}

func TestNativeSurveyUsesStructuralFamilyIdentityAndBoundsMembers(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	settings := trap.Default()
	settings.Survey = trap.SurveyDefault()
	settings.Survey.FamilySites = 1
	if e = s.setSurveyMode(ctx, true, surveySettingsEpoch(&settings)); e != nil {
		t.Fatal(e)
	}
	family := trap.FamilyID([]uint64{1, 2, 3})
	for i := 0; i < 3; i++ {
		ok, e := s.reserveFamilySurvey(ctx, family, "one.test", trap.Digest("delivery"), settings.Survey)
		if e != nil || !ok {
			t.Fatal("structural-family reservation", family, ok, e)
		}
	}
	if ok, e := s.reserveFamilySurvey(ctx, family, "two.test", trap.Digest("other"), settings.Survey); e != nil || ok {
		t.Fatal("family member limit", ok, e)
	}
}

func TestSurveyCharacterizationIgnoresSampleAndRatioDrift(t *testing.T) {
	f := trap.Finding{Status: "suspected", Signals: []trap.Signal{{Group: "url_generation", Mechanism: "growth", Met: true, Value: .9, Samples: 10}}}
	first := surveyCharacterization(f)
	f.Signals[0].Value = .95
	f.Signals[0].Samples = 20
	if surveyCharacterization(f) != first {
		t.Fatal("additional measurements incorrectly reset characterization budget")
	}
	f.Signals = append(f.Signals, trap.Signal{Group: "content_redundancy", Mechanism: "equivalent", Met: true})
	if surveyCharacterization(f) == first {
		t.Fatal("new mechanism did not change characterization")
	}
}

func TestSurveyOutstandingCompletionUsesAdmissionEpochAndSettingsAfterEdit(t *testing.T) {
	ctx := context.Background()
	policy, root := pageQueueFixture(t)
	settings := trap.Default()
	settings.Expanded = trap.ExpandedDefault()
	settings.Survey = trap.SurveyDefault()
	settings.Survey.NoNewEvidence = 1
	q, e := OpenSpineQueue(ctx, filepath.Join(root, "frontier"), ReadyQueueOptions{Key: root, Strategy: TrapSurvey, MaxPending: 32, HistoryBytes: 1 << 20, Policy: policy, Traps: &settings}, 2)
	if e != nil {
		t.Fatal(e)
	}
	defer q.Close()
	sources, e := q.NativeReportSources()
	if e != nil {
		t.Fatal(e)
	}
	s := sources[q.ownerIndex("site.test")].Store
	p, e := trap.BuildPageEvidence("https://site.test/page/1", "", trap.Digest("harmless fixture"), trap.HashVector{1, 2, 3}, nil, true)
	if e != nil {
		t.Fatal(e)
	}
	f, e := s.observePattern(ctx, "observation", 1, p, settings)
	if e != nil {
		t.Fatal(e)
	}
	epoch := surveySettingsEpoch(&settings)
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("delivery-%d", i)
		w := Work{URL: p.URI, Origin: f.Origin, Site: f.Site, RequestID: id}
		if ok, e := s.reserveSiteSurvey(ctx, w, f, settings.Survey); e != nil || !ok {
			t.Fatal(ok, e)
		}
	}
	// An existing queued delivery may complete after settings or strategy edits.
	settings.Survey.NoNewEvidence = 100
	q.options.Strategy = HostDiverse
	q.options.Traps = nil
	if e = s.setSurveyMode(ctx, false, surveySettingsEpoch(&settings)); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 2; i++ {
		c := message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: p.URI, RequestID: types.UUID(fmt.Sprintf("delivery-%d", i))}}}
		for replay := 0; replay < 2; replay++ {
			if e = q.finishSurveyAnalysis(ctx, c); e != nil {
				t.Fatal(e)
			}
		}
	}
	v, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer v.reader.release()
	state, e := readSurveyScope(s, v, surveyKey(epoch, "pattern", f.Site+"/"+f.ID))
	if e != nil || state.Budget.Used != 2 || len(state.Budget.Outstanding) != 0 || state.Budget.Status != "sample_complete" {
		t.Fatal("old reservations lost, double-spent, or completed under new settings", state, e)
	}
}

func TestSurveyReservationCommitFaultReplayPreservesOneCredit(t *testing.T) {
	for _, afterSync := range []bool{false, true} {
		t.Run(fmt.Sprint(afterSync), func(t *testing.T) {
			ctx := context.Background()
			_, policy, _ := originTestStore(t)
			path := filepath.Join(t.TempDir(), "owner")
			settings := trap.Default()
			settings.Survey = trap.SurveyDefault()
			epoch := surveySettingsEpoch(&settings)
			open := func() *SpineStore {
				s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
				if e != nil {
					t.Fatal(e)
				}
				if e = s.setSurveyMode(ctx, true, epoch); e != nil {
					t.Fatal(e)
				}
				return s
			}
			s := open()
			defer func() { s.Close() }()
			f := trap.Finding{ID: trap.FindingID("https://site.test", "/page/{number}"), Pattern: "/page/{number}"}
			w := Work{URL: "https://site.test/page/1", Origin: "https://site.test", Site: "site.test", RequestID: "probe"}
			fault := errors.New("controlled survey commit failure")
			s.commitBatch = func(b *pebble.Batch) error {
				if afterSync {
					if e := b.Commit(pebble.Sync); e != nil {
						return e
					}
				}
				return fault
			}
			if _, e := s.reserveSiteSurvey(ctx, w, f, settings.Survey); !errors.Is(e, fault) {
				t.Fatal("fault boundary was not exercised", e)
			}
			if e := s.Close(); e != nil {
				t.Fatal(e)
			}
			s = open()
			for replay := 0; replay < 3; replay++ {
				if ok, e := s.reserveSiteSurvey(ctx, w, f, settings.Survey); e != nil || !ok {
					t.Fatal(ok, e)
				}
			}
			v, e := s.acquireSpineView(true)
			if e != nil {
				t.Fatal(e)
			}
			defer v.reader.release()
			for _, scope := range []struct{ kind, key string }{{"pattern", w.Site + "/" + f.ID}, {"site", w.Site}} {
				state, e := readSurveyScope(s, v, surveyKey(epoch, scope.kind, scope.key))
				if e != nil || state.Budget.Used != 1 || len(state.Budget.Outstanding) != 1 {
					t.Fatal("partial commit or replay changed probe ownership", scope, state, e)
				}
			}
		})
	}
}

func TestSurveyFamilyQuarantineDoesNotBlockUnrelatedMemberOrRewriteBlockedReferences(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	settings := trap.Default()
	p := trap.SurveyDefault()
	epoch := surveySettingsEpoch(&settings)
	if e = s.setSurveyMode(ctx, true, epoch); e != nil {
		t.Fatal(e)
	}
	family := trap.FamilyID([]uint64{1, 2, 3})
	if ok, e := s.reserveFamilySurvey(ctx, family, "blocked.test", "first", p); e != nil || !ok {
		t.Fatal(ok, e)
	}
	if _, e = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(e, protection.ErrBlocked) {
		t.Fatal(e)
	}
	if ok, e := s.reserveFamilySurvey(ctx, family, "allowed.test", "second", p); e != nil || !ok {
		t.Fatal("unrelated family member stalled behind cleanup", ok, e)
	}
	v, e := s.acquireSpineView(true)
	if e != nil {
		t.Fatal(e)
	}
	defer v.reader.release()
	raw, e := s.preparedURLValue(v, surveyKey(epoch, "family", family))
	if e != nil {
		t.Fatal(e)
	}
	if e = policy.CheckPayload(raw); e != nil {
		t.Fatal("new write retained quarantined member", e)
	}
	state, e := readSurveyScope(s, v, surveyKey(epoch, "family", family))
	if e != nil || len(state.Members) != 1 || state.Members[0] != "allowed.test" || state.Budget.Used != 1 {
		t.Fatal(state, e)
	}
}

func TestSurveyCancelledFamilyReservationReleasesSiteCredit(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "owner"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	settings := trap.Default()
	p := trap.SurveyDefault()
	p.FamilySites = 1
	if e = s.setSurveyMode(ctx, true, surveySettingsEpoch(&settings)); e != nil {
		t.Fatal(e)
	}
	family := trap.FamilyID([]uint64{1, 2, 3})
	for i := 0; i < 3; i++ {
		ok, e := s.reserveFamilySurvey(ctx, family, "one.test", "replayed", p)
		if e != nil || !ok {
			t.Fatal(ok, e)
		}
	}
	for i := 0; i < 3; i++ {
		if e = s.cancelFamilySurvey(ctx, family, "replayed", "one.test"); e != nil {
			t.Fatal(e)
		}
	}
	if ok, e := s.reserveFamilySurvey(ctx, family, "two.test", "new", p); e != nil || !ok {
		t.Fatal("cancelled reservation consumed the sampled-site limit", ok, e)
	}
}
