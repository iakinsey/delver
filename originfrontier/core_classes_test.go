package originfrontier

import "testing"

func TestResidentClassesKeepOrderingCreditsAndNormalProvenance(t *testing.T) {
	c := NewCore()
	rows := []Work{{ID: 1, URL: "https://site.test/1", Origin: "https://site.test", Site: "site.test", Depth: 10}, {ID: 2, URL: "https://site.test/2", Origin: "https://site.test", Site: "site.test", Depth: 5, Repeated: true}, {ID: 3, URL: "https://site.test/3", Origin: "https://site.test", Site: "site.test", Depth: 1}, {ID: 4, URL: "https://site.test/4", Origin: "https://site.test", Site: "site.test", Depth: 0, Repeated: true}}
	for _, w := range rows {
		if _, err := c.Add(w); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.enableClasses(); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		strategy Strategy
		class    int
		ids      [2]uint64
	}{{BreadthFirst, 0, [2]uint64{3, 1}}, {DepthFirst, 0, [2]uint64{1, 3}}, {BreadthFirst, 1, [2]uint64{4, 2}}, {DepthFirst, 1, [2]uint64{2, 4}}} {
		got, err := c.PeekClass(test.strategy, 2, nil, test.class)
		if err != nil || len(got) != 2 || got[0].ID != test.ids[0] || got[1].ID != test.ids[1] {
			t.Fatal("class changed traversal order", test, got, err)
		}
		for _, w := range got {
			if c.entries[w.ID] != c.classes[test.class].entries[w.ID] {
				t.Fatal("peek left a stale payload alias")
			}
		}
	}
	if got, err := c.PeekClass(BreadthFirst, 1, map[string]int{"https://site.test": 0}, 1); err != nil || len(got) != 0 {
		t.Fatal("busy origin bypassed credit", got, err)
	}
	normal := rows[1]
	normal.ID = 99
	normal.Repeated = false
	normal.Depth = 2
	if _, err := c.Add(normal); err != nil {
		t.Fatal(err)
	}
	if c.Len() != 4 || c.classes[0].Len() != 3 || c.classes[1].Len() != 1 || c.entries[2].work.Repeated || c.entries[2].work.Depth != 2 {
		t.Fatal("normal provenance failed to promote existing work")
	}
	repeated := normal
	repeated.Repeated = true
	repeated.Depth = 0
	if _, err := c.Add(repeated); err != nil {
		t.Fatal(err)
	}
	if c.entries[2].work.Repeated || c.entries[2].work.Depth != 0 {
		t.Fatal("better repeated path overwrote normal provenance")
	}
	c.Reward("site.test", true)
	if c.scores["site.test"] != .2 || c.classes[0].scores["site.test"] != .2 || c.classes[1].scores["site.test"] != .2 {
		t.Fatal("adaptive reward applied more than once")
	}
	for _, id := range c.originIDs("https://site.test") {
		c.Remove(id)
	}
	if c.Len() != 0 || c.originPending("https://site.test") != 0 || len(c.urls) != 0 {
		t.Fatal("origin removal stranded another priority class")
	}
}
