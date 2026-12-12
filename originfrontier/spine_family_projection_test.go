package originfrontier

import (
	"context"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
)

func TestSpineFamilyProjectionSharesSourceBoundaryAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	path := filepath.Join(root, "spine")
	s, e := OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { s.Close() }()
	family := repetition.Update{Epoch: "epoch", Families: []repetition.Family{{ID: "family", Representative: "http://site.test/a", Epoch: "epoch", Sites: 3, SupportSites: 3, Confirmed: true, Observations: 9}}, Hosts: []repetition.Host{{URI: "http://site.test/a", Site: "site.test", Host: "site.test", Family: "family", Epoch: "epoch", Samples: 3, Dominance: 1}}}
	input := NativeEffects{Identity: "analysis", Work: []Work{{URL: "http://site.test/new", Origin: "http://site.test", Site: "site.test"}}, Visited: []string{"http://site.test/a"}, Repeated: []repetition.Update{family}}
	before := s.syncCommits.Load()
	effect, e := s.CommitEffects(ctx, input)
	if e != nil {
		t.Fatal(e)
	}
	if s.syncCommits.Load() != before+1 {
		t.Fatal("family input introduced another source commit")
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = OpenSpineStore(path, "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	rows, e := s.ReportEffects(ctx, 0, 128)
	if e != nil || len(rows) != 1 || len(rows[0].Repeated) != 1 || rows[0].Repeated[0].Families[0].SupportSites != 3 {
		t.Fatal(rows, e)
	}
	receiver, e := report.Open(filepath.Join(root, "receiver.sqlite"), false)
	if e != nil {
		t.Fatal(e)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	through, debt, e := s.ProjectReportPass(ctx, receiver, "native/owner")
	if e != nil || through != effect.Sequence || debt != 0 {
		t.Fatal(through, debt, e)
	}
	revision, e := receiver.RepeatedRevision(ctx)
	if e != nil || revision != 1 {
		t.Fatal(revision, e)
	}
	if _, e = s.CommitEffects(ctx, input); e != nil {
		t.Fatal(e)
	}
	if _, debt, e = s.ProjectReportPass(ctx, receiver, "native/owner"); e != nil || debt != 0 {
		t.Fatal(debt, e)
	}
	next, e := receiver.RepeatedRevision(ctx)
	if e != nil || next != revision {
		t.Fatal("replay repeated family projection", next, e)
	}
	pending, _, _, _ := s.Counts()
	if pending != 1 {
		t.Fatal("family projection lost unrelated pending work", pending)
	}
}

func TestSpineFamilyProjectionCleanupDoesNotBlockUnrelatedMembers(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	b := &SpinePageBackend{Store: s}
	input := NativeEffects{Identity: "mixed-family", Repeated: []repetition.Update{{Epoch: "epoch", Families: []repetition.Family{{ID: "family", Representative: "http://drop.test/a", Sites: 3, Confirmed: true}}}, {Epoch: "epoch", Hosts: []repetition.Host{{Host: "keep.test", URI: "http://keep.test/a", Family: "family", Dominance: 1, FamilyObservations: 9}, {Host: "drop.test", URI: "http://drop.test/a", Family: "family"}}}}}
	if _, e = s.CommitEffects(ctx, input); e != nil {
		t.Fatal(e)
	}
	if _, e = policy.Trigger("http://drop.test/", "synthetic", "crawl", "run", 0); e != protection.ErrBlocked {
		t.Fatal(e)
	}
	match := func(raw string) bool { u, e := url.Parse(raw); return e == nil && u.Hostname() == "drop.test" }
	if _, _, _, e = b.CleanupMetadata(ctx, 0, match, false); e == nil {
		t.Fatal("verification missed family metadata")
	}
	if _, _, done, e := b.CleanupMetadata(ctx, 0, match, true); e != nil || !done {
		t.Fatal(done, e)
	}
	rows, e := s.ReportEffects(ctx, 0, 128)
	if e != nil || len(rows) != 1 || len(rows[0].Repeated) != 1 {
		t.Fatal(rows, e)
	}
	hosts := rows[0].Repeated[0].Hosts
	if len(hosts) != 1 || hosts[0].URI != "http://keep.test/a" || hosts[0].Family != "" || hosts[0].Dominance != 0 {
		t.Fatal("family association propagated a restricted-content block", hosts)
	}
	if e = policy.Check(hosts[0].URI); e != nil {
		t.Fatal("unrelated member was blocked", e)
	}
	if _, e = s.CommitEffects(ctx, input); e != protection.ErrBlocked {
		t.Fatal("blocked family input replay was accepted", e)
	}
}
