package originfrontier

import (
	"fmt"
	"reflect"
	"testing"
)

func TestBoundedHistoryRestoreIsReproducibleDespiteMapIteration(t *testing.T) {
	state := WarmState{Seen: map[string][]uint64{}, Pending: []Work{{ID: 1, URL: "http://pending.test/a", Origin: "http://pending.test", Site: "pending.test", Depth: 2, Hops: 1}}}
	for site := 0; site < 8; site++ {
		key := fmt.Sprintf("site-%d.test", site)
		for i := 0; i < 64; i++ {
			state.Seen[key] = append(state.Seen[key], URLFingerprint(fmt.Sprintf("http://%s/%d", key, i)))
		}
	}
	var expected *HistoryState
	for i := 0; i < 20; i++ {
		core, err := RestoreWarm(state)
		if err != nil {
			t.Fatal(err)
		}
		if err = core.BoundHistory(1024); err != nil {
			t.Fatal(err)
		}
		snapshot := core.history.snapshot()
		if i == 0 {
			expected = snapshot
		} else if !reflect.DeepEqual(expected, snapshot) {
			t.Fatal("same capture restored different history hints")
		}
		if core.history.Suppresses(Work{URL: "http://pending.test/a", Origin: "http://pending.test", Site: "pending.test", Depth: 1, Hops: 1}) {
			t.Fatal("restore suppressed a better pending path")
		}
	}
}
