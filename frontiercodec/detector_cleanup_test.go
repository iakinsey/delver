package frontiercodec

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/repetition"
)

func TestOfflineDetectorCleanupPreservesUnrelatedRowsAndInvalidatesHotView(t *testing.T) {
	ctx := context.Background()
	m, _ := NewManifest("pebble", strings.Repeat("b", 64), 2, 32<<20)
	l, err := Create(filepath.Join(t.TempDir(), "db"), m)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	match := func(s string) bool { return strings.Contains(s, "blocked.test") }
	for _, host := range []string{"blocked.test", "safe.test"} {
		owner, _ := m.RouteCanonicalSite(host)
		raw, _ := json.Marshal(repetition.SiteState{Window: []repetition.Observation{{URI: "https://" + host + "/", Family: "f", Eligible: true}}})
		hot, _ := json.Marshal(frontier.BuildHostRouting([]repetition.Observation{{URI: "https://" + host + "/", Family: "f", Eligible: true}}, host, "e", repetition.Default()))
		if err = l.Commit(ctx, owner, []Mutation{{Record: Record{[]byte("repeated/site/" + host), raw}}, {Record: Record{[]byte("native/repeated-host-routing/" + host), hot}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = l.CleanOfflineDetectorMetadata(ctx, match, true); err == nil {
		t.Fatal("verification accepted blocked row")
	}
	if err = l.CleanOfflineDetectorMetadata(ctx, match, false); err != nil {
		t.Fatal(err)
	}
	if err = l.CleanOfflineDetectorMetadata(ctx, match, true); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"blocked.test", "safe.test"} {
		owner, _ := m.RouteCanonicalSite(host)
		for _, prefix := range []string{"repeated/site/", "native/repeated-host-routing/"} {
			if err = l.WithReadView(ctx, owner, func(r Reader) error {
				_, err := r.Get(ctx, []byte(prefix+host))
				if host == "blocked.test" {
					if !errors.Is(err, ErrNotFound) {
						t.Fatal("blocked metadata survived", err)
					}
				} else if err != nil {
					t.Fatal("unrelated metadata removed", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	l.workerStarted.Store(true)
	if err = l.CleanOfflineDetectorMetadata(ctx, match, false); err == nil {
		t.Fatal("offline cleanup admitted active workers")
	}
}
