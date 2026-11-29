package frontier

import (
	"context"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRepeatedRedirectTargetsDoNotClassifyUnrelatedReferrers(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	for i := 0; i < 9; i++ {
		c, links := repeatedFixture(fmt.Sprintf("independent-%d.test", i), repeatedBody("common login"), i+1)
		c.EffectiveURI = "http://shared-login.test/login"
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
	}
	target, active := repeatedActive(t, s, "shared-login.test")
	require.False(t, active)
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var family repeatedFamily
		require.NoError(t, read(tx, "repeated/family/"+target.Family, &family))
		require.Equal(t, 1, family.SupportSites)
		for i := 0; i < 9; i++ {
			var h repeatedSite
			require.ErrorIs(t, read(tx, fmt.Sprintf("repeated/site/independent-%d.test", i), &h), badger.ErrKeyNotFound)
		}
		return nil
	}))
	// Even when the destination has independently confirmed mirrors, referrers
	// cannot borrow that family's content or independent-site support.
	for i := 0; i < 3; i++ {
		c, links := repeatedFixture(fmt.Sprintf("actual-mirror-%d.test", i), repeatedBody("common login"), 20+i)
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
	}
	_, active = repeatedActive(t, s, "shared-login.test")
	require.True(t, active)
	ledger, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	require.NoError(t, err)
	defer ledger.Close()
	for i := 0; i < 9; i++ {
		uri := fmt.Sprintf("http://independent-%d.test/login", i)
		require.NoError(t, ledger.Discover(ctx, []report.URL{{URI: "http://outside.test/", Origin: uri}}))
		require.NoError(t, ledger.Response(ctx, uri, 200))
	}
	require.NoError(t, ledger.Response(ctx, "http://outside.test/", 200))
	require.NoError(t, s.FlushRepeated(ctx, ledger))
	options := report.DefaultAtlasOptions()
	options.FoldRepeatedPages = true
	path := filepath.Join(t.TempDir(), "atlas.sqlite")
	info, err := ledger.GenerateAtlas(ctx, path, "redirect-controls", options, func(string) {})
	require.NoError(t, err)
	require.Equal(t, 10, info.Hosts)
	for i := 0; i < 9; i++ {
		name := fmt.Sprintf("independent-%d.test", i)
		found, err := report.AtlasSearch(ctx, path, name, info.ID)
		require.NoError(t, err)
		require.Len(t, found, 1)
		require.Equal(t, name, found[0].Name)
	}
}

func TestRepeatedHistoricalGatewaysRetainOwnEvidenceThroughForwardsAndFailures(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	family := confirmRepeatedFixture(t, s)
	for i := 0; i < 40; i++ {
		c, links := repeatedFixture("mirror-1.test", repeatedBody("shared"), 100+i)
		c.URI = fmt.Sprintf("http://mirror-1.test/?action=%d", i)
		c.EffectiveURI = "http://mirror-0.test/?action=1"
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
		c, links = repeatedFixture("mirror-2.test", "", 200+i)
		c.Success = false
		c.HTTPCode = 0
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
	}
	for _, name := range []string{"mirror-0.test", "mirror-1.test", "mirror-2.test"} {
		h, active := repeatedActive(t, s, name)
		require.True(t, active)
		require.Equal(t, family, h.Family)
		require.Positive(t, h.Eligible)
	}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var f repeatedFamily
		require.NoError(t, read(tx, "repeated/family/"+family, &f))
		require.Equal(t, 3, f.SupportSites)
		return nil
	}))
}

func TestRepeatedHistoricalReplayRebuildsLegacyFailuresWithoutOverwritingLiveContent(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	for i := 0; i < 3; i++ {
		c, links := repeatedFixture(fmt.Sprintf("historical-%d.test", i), repeatedBody("old replicated content"), 1)
		require.NoError(t, s.update(func(tx *badger.Txn) error {
			if err := write(tx, "repeated/page/"+repeatedPageKey(c.URI), repeatedPage{URI: c.URI, Timestamp: 1000, Epoch: "previous-classifier", Event: "later-failed-fetch", Reason: "unsuccessful"}); err != nil {
				return err
			}
			return write(tx, "repeated/site/"+fmt.Sprintf("historical-%d.test", i), repeatedSite{Host: repetition.Host{Epoch: "previous-classifier"}, LastLive: time.Now().UnixNano()})
		}))
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, time.Now().UnixNano()))
	}
	for i := 0; i < 3; i++ {
		_, active := repeatedActive(t, s, fmt.Sprintf("historical-%d.test", i))
		require.True(t, active)
	}
	live, links := repeatedFixture("historical-0.test", repeatedBody("independent live content"), 2000)
	require.NoError(t, s.AnalyzeRepeated(ctx, string(live.RequestID), live, links, 0))
	old, links := repeatedFixture("historical-0.test", repeatedBody("old replicated content"), 1)
	require.NoError(t, s.AnalyzeRepeated(ctx, string(old.RequestID), old, links, time.Now().UnixNano()))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var page repeatedPage
		require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(live.URI), &page))
		require.Equal(t, string(live.RequestID), page.Event)
		return nil
	}))
}

func TestRepeatedHistoricalEvidenceCanFillAfterLiveFailure(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	epoch := time.Now().UnixNano()
	for i := 0; i < 3; i++ {
		host := fmt.Sprintf("recover-%d.test", i)
		failure, links := repeatedFixture(host, "", 100)
		failure.Success = false
		failure.HTTPCode = 0
		require.NoError(t, s.AnalyzeRepeated(ctx, string(failure.RequestID), failure, links, 0))
		content, links := repeatedFixture(host, repeatedBody("historical gateway content"), 1)
		require.NoError(t, s.AnalyzeRepeated(ctx, string(content.RequestID), content, links, epoch))
		require.NoError(t, s.view(func(tx *badger.Txn) error {
			var page repeatedPage
			require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(content.URI), &page))
			require.Equal(t, string(failure.RequestID), page.Event)
			require.Equal(t, "unsuccessful", page.Reason)
			return nil
		}))
	}
	for i := 0; i < 3; i++ {
		h, active := repeatedActive(t, s, fmt.Sprintf("recover-%d.test", i))
		require.True(t, active)
		require.Equal(t, 1, h.Eligible)
	}
}

func TestRepeatedDifferentDestinationsCannotCollide(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	ids := map[string]bool{}
	for group := 0; group < 3; group++ {
		for i := 0; i < 3; i++ {
			c, _ := repeatedFixture(fmt.Sprintf("destination-control-%d-%d.test", group, i), repeatedBody("same structure same visible text"), 1)
			links := []string{fmt.Sprintf("http://destination-%d.test/", group)}
			require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
		}
		h, active := repeatedActive(t, s, fmt.Sprintf("destination-control-%d-0.test", group))
		require.True(t, active)
		ids[h.Family] = true
	}
	require.Len(t, ids, 3)
}
func TestRepeatedConfiguredDestinationLimitPersists(t *testing.T) {
	for _, n := range []int{129, 256, 4096} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			settings := repetition.Default()
			settings.MaxDestinations = n
			s := repeatedTestStore(t, settings)
			c, _ := repeatedFixture("many-links.test", repeatedBody("normal directory"), 1)
			links := make([]string, n)
			for i := range links {
				links[i] = fmt.Sprintf("http://distinct-%d.test/", i)
			}
			require.NoError(t, s.AnalyzeRepeated(context.Background(), string(c.RequestID), c, links, 0))
			h, _ := repeatedActive(t, s, "many-links.test")
			require.Equal(t, 1, h.Eligible)
		})
	}
}

func TestRepeatedUnknownSuccessfulContentStillExpiresOldMembership(t *testing.T) {
	s := repeatedTestStore(t, repetition.Default())
	confirmRepeatedFixture(t, s)
	for i := 0; i < 20; i++ {
		c, links := repeatedFixture("mirror-1.test", strings.Repeat("x", 257<<10), 100+i)
		require.NoError(t, s.AnalyzeRepeated(context.Background(), string(c.RequestID), c, links, 0))
	}
	h, active := repeatedActive(t, s, "mirror-1.test")
	require.False(t, active)
	require.Empty(t, h.Family)
	require.Zero(t, h.Eligible)
	require.Len(t, h.Window, 20)
}

func TestRepeatedForwardedSourceNeverBorrowsTargetPriority(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	confirmRepeatedFixture(t, s)
	c, links := repeatedFixture("mirror-0.test", repeatedBody("independent destination"), 100)
	c.EffectiveURI = "http://separate.test/article"
	require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var page repeatedPage
		require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(c.URI), &page))
		require.Empty(t, page.Family)
		require.Equal(t, "forwarded", page.Reason)
		return nil
	}))
}
func TestRepeatedRedirectProtectionPurgesBothContentAndRequestedMetadata(t *testing.T) {
	for _, blocked := range []string{"referrer.test", "destination.test"} {
		t.Run(blocked, func(t *testing.T) {
			ctx := context.Background()
			s := repeatedTestStore(t, repetition.Default())
			c, links := repeatedFixture("referrer.test", repeatedBody("redirected body"), 1)
			c.EffectiveURI = "http://destination.test/page"
			require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
			policy, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			require.NoError(t, err)
			defer policy.Close()
			_, err = policy.Trigger("http://"+blocked+"/", "synthetic", "crawl", "run", 0)
			require.ErrorIs(t, err, protection.ErrBlocked)
			s.SetProtection(policy)
			match := protection.NewMatcher(nil, []protection.Target{{Site: blocked}}).Matches
			require.NoError(t, s.PurgeMatching(ctx, match))
			require.NoError(t, s.VerifyNoMatches(ctx, match))
			require.ErrorIs(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0), protection.ErrBlocked)
			require.NoError(t, s.VerifyNoMatches(ctx, match))
		})
	}
}
func TestRepeatedProfileUpgradeRetainsExistingExemptFamily(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	current := s.repeatedEpoch
	s.repeatedEpoch = "previous-profile-version"
	family := confirmRepeatedFixture(t, s)
	require.NoError(t, s.SetFamilyExempt(ctx, family, true))
	s.repeatedEpoch = current
	for i := 0; i < 3; i++ {
		c, links := repeatedFixture(fmt.Sprintf("mirror-%d.test", i), repeatedBody("shared"), 1)
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, time.Now().UnixNano()))
	}
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var f repeatedFamily
		require.NoError(t, read(tx, "repeated/family/"+family, &f))
		require.True(t, f.Exempt)
		require.Equal(t, 3, f.Sites)
		require.Equal(t, 3, f.SupportSites)
		require.Equal(t, current, f.Epoch)
		return nil
	}))
	for i := 0; i < 3; i++ {
		_, active := repeatedActive(t, s, fmt.Sprintf("mirror-%d.test", i))
		require.False(t, active)
	}
}

func TestRepeatedSameHostHTTPSRedirectRetainsContentOwnership(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	family := confirmRepeatedFixture(t, s)
	c, links := repeatedFixture("mirror-0.test", repeatedBody("shared"), 100)
	c.EffectiveURI = "https://mirror-0.test/secure"
	require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 0))
	require.NoError(t, s.view(func(tx *badger.Txn) error {
		var page repeatedPage
		require.NoError(t, read(tx, "repeated/page/"+repeatedPageKey(c.URI), &page))
		require.Equal(t, family, page.Family)
		return nil
	}))
}

func TestRepeatedUpgradeMemberInspectionDoesNotShowStaleMembership(t *testing.T) {
	ctx := context.Background()
	s := repeatedTestStore(t, repetition.Default())
	family := confirmRepeatedFixture(t, s)
	s.repeatedEpoch = "upgraded-profile"
	for i := 0; i < 2; i++ {
		c, links := repeatedFixture(fmt.Sprintf("mirror-%d.test", i), repeatedBody("shared"), 1)
		require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 1))
	}
	members, err := s.RepeatedMembers(ctx, family, "", "", 100)
	require.NoError(t, err)
	require.Len(t, members.Hosts, 2)
	result, err := s.RepeatedPages(ctx, "mirror-2.test", "", 100)
	require.NoError(t, err)
	require.Empty(t, result.Families)
	c, links := repeatedFixture("mirror-2.test", repeatedBody("independent content after upgrade"), 100)
	require.NoError(t, s.AnalyzeRepeated(ctx, string(c.RequestID), c, links, 1))
	members, err = s.RepeatedMembers(ctx, family, "", "", 100)
	require.NoError(t, err)
	require.Len(t, members.Hosts, 2)
	for _, host := range members.Hosts {
		require.NotEqual(t, "mirror-2.test", host.Site)
	}
}
