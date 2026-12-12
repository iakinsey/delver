package report

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
)

func TestRepeatedMetadataWithoutURIRetainsProtectionFence(t *testing.T) {
	policy, err := protection.Open(filepath.Join(t.TempDir(), "protection.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer policy.Close()
	if _, err = policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	for _, host := range []repetition.Host{{Host: "blocked.test"}, {Site: "blocked.test"}, {Host: "child.blocked.test", Site: "blocked.test"}} {
		for _, many := range []bool{false, true} {
			update := repetition.Update{Revision: 3, Epoch: "epoch"}
			if many {
				update.Hosts = []repetition.Host{host}
			} else {
				update.Host = &host
			}
			filtered, references, err := filterRepeatedUpdates(policy, []repetition.Update{update})
			if err != nil || len(filtered) != 1 || filtered[0].Host != nil || len(filtered[0].Hosts) != 0 || len(references) != 0 || filtered[0].Revision != update.Revision {
				t.Fatal("blocked identity reset escaped write fence", filtered, references, err)
			}
		}
	}
	allowed := repetition.Update{Revision: 4, Epoch: "epoch", Host: &repetition.Host{Host: "allowed.test", Site: "allowed.test"}}
	filtered, references, err := filterRepeatedUpdates(policy, []repetition.Update{allowed})
	if err != nil || len(filtered) != 1 || filtered[0].Host == nil || len(references) == 0 {
		t.Fatal("unrelated identity reset was suppressed", err)
	}
	// The returned identities must also guard a block activated after filtering.
	if _, err = policy.Trigger("https://allowed.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	called := false
	err = policy.GuardMany(references, func() error { called = true; return nil })
	if !errors.Is(err, protection.ErrBlocked) || called {
		t.Fatal("late block did not fence the filtered metadata write", err)
	}
}
