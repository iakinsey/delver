package originfrontier

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
)

func TestNativeRepeatedLocationsRejectMissingAndBorrowedDestinations(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, h := range []repetition.Host{
		{Host: "target.test", Site: "target.test"},
		{Host: "target.test", Site: "target.test", URI: "https://other.test/"},
		{Host: "target.test", Site: "other.test", URI: "https://target.test/"},
	} {
		before := s.writesCount.Load()
		if _, err = s.CommitEffects(ctx, NativeEffects{Identity: "invalid", Repeated: []repetition.Update{{Host: &h}}}); err == nil {
			t.Fatal("accepted unverifiable host", h)
		}
		if s.writesCount.Load() != before {
			t.Fatal("invalid metadata reached durable owner")
		}
	}
	for _, tc := range []struct{ host, uri string }{{"sub.site.test", "https://sub.site.test/a"}, {"::1", "http://[::1]/a"}, {"é.test", "https://xn--9ca.test/a"}} {
		h := repetition.Host{Host: tc.host, Site: site.Key(tc.uri), URI: tc.uri}
		if err = validateNativeRepeatedLocations([]repetition.Update{{Host: &h}}); err != nil {
			t.Fatal(tc, err)
		}
	}
	if err = validateNativeRepeatedLocations([]repetition.Update{{Families: []repetition.Family{{ID: "removed"}}}}); err != nil {
		t.Fatal("deletion marker rejected", err)
	}
}
