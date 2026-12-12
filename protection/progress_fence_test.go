package protection

import (
	"errors"
	"testing"
	"time"
)

func TestCleanupProgressPreservesEnforcementFence(t *testing.T) {
	p := policy(t)
	incident, err := p.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0)
	if !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	fence := p.WriteFence()
	index := p.current.Load()
	for n := 0; n < 8; n++ {
		incident.State = "purging"
		incident.Cleanup = &CleanupProgress{Phase: "purging", Processed: int64(n * 128), Updated: time.Now()}
		incident.Progress = map[string]string{"destination": "purging"}
		if err = p.SetIncident(incident); err != nil {
			t.Fatal(err)
		}
		if err = fence(); err != nil {
			t.Fatalf("cleanup invalidated its own fence: %v", err)
		}
		if p.current.Load() != index {
			t.Fatal("progress replaced immutable enforcement")
		}
	}
	if !errors.Is(p.Check("http://blocked.test/"), ErrBlocked) || p.Check("http://keep.test/") != nil {
		t.Fatal("progress changed enforcement")
	}
	if _, err = p.Trigger("http://newly-blocked.test/", "synthetic", "crawl", "run", 0); !errors.Is(err, ErrBlocked) {
		t.Fatal(err)
	}
	if err = fence(); !errors.Is(err, ErrChanged) {
		t.Fatal("new quarantine did not invalidate old write fence", err)
	}
}
