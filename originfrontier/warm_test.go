package originfrontier

import "testing"

func TestRAMFixtureProjectionPreservesPendingAndSeen(t *testing.T) {
	c := NewCore()
	put(t, c, 1, "a.test", "a.test", 2)
	put(t, c, 2, "b.test", "b.test", 7)
	c.Remember("a.test", "https://a.test/old")
	s := c.WarmSnapshot()
	r, err := RestoreWarm(s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Len() != 2 || r.known != 1 || !r.wasSeen("a.test", "https://a.test/old") {
		t.Fatal(r.stats())
	}
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		rows, err := r.Window(strategy, 2, nil)
		if err != nil || len(rows) != 2 {
			t.Fatal(rows, err)
		}
	}
	// Projection owns its slices; preparing another fixture cannot mutate the
	// running owner's active heap or fingerprint maps.
	s.Pending[0].Depth = 99
	s.Seen["a.test"][0] = 0
	if c.entries[1].work.Depth != 2 || !c.wasSeen("a.test", "https://a.test/old") {
		t.Fatal("fixture aliases owner state")
	}
}
