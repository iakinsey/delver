package frontiercodec

import (
	"context"
	"errors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types/message"
	"testing"
)

func TestPreparedDiscoveryFenceChecksEveryBoundaryAndChangedReferences(t *testing.T) {
	policy := checkedPolicy(t)
	fence := preparedDiscoveryFence(policy)
	rows := []message.FetcherRequest{{URI: "https://safe.test/", Origin: "https://source.test/"}}
	calls := 0
	commit := func() error { calls++; return nil }
	for i := 0; i < 6; i++ {
		if err := fence(rows, commit); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := policy.Trigger("https://blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	changed := []message.FetcherRequest{{URI: "https://safe.test/", ScopeRoot: "https://blocked.test/"}}
	if err := fence(changed, commit); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("new references bypassed fence", err)
	}
	if _, err := policy.Trigger("https://source.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	if err := fence(rows, commit); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal("cached decision survived activation", err)
	}
	if calls != 6 {
		t.Fatal("blocked write ran", calls)
	}
	if err := policy.WaitWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
}
