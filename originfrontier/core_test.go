package originfrontier

import (
	"fmt"
	"testing"
)

func put(t *testing.T, c *Core, id uint64, origin, site string, depth int) {
	t.Helper()
	if _, err := c.Add(Work{ID: id, URL: fmt.Sprintf("https://%s/%d", origin, id), Origin: origin, Site: site, Depth: depth}); err != nil {
		t.Fatal(err)
	}
}
func TestFourStrategies(t *testing.T) {
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		t.Run(string(strategy), func(t *testing.T) {
			c := NewCore()
			put(t, c, 1, "a.test", "a.test", 2)
			put(t, c, 2, "b.test", "b.test", 0)
			put(t, c, 3, "c.test", "c.test", 5)
			c.Reward("a.test", true)
			rows, err := c.Window(strategy, 3, nil)
			if err != nil || len(rows) != 3 || c.Len() != 3 {
				t.Fatal(rows, err, c.Len())
			}
			switch strategy {
			case BreadthFirst:
				if rows[0].ID != 2 {
					t.Fatal(rows)
				}
			case DepthFirst:
				if rows[0].ID != 3 {
					t.Fatal(rows)
				}
			case Adaptive:
				if rows[0].ID != 1 {
					t.Fatal(rows)
				}
			case HostDiverse:
				seen := map[string]bool{}
				for _, row := range rows {
					seen[row.Site] = true
				}
				if len(seen) != 3 {
					t.Fatal(rows)
				}
			}
		})
	}
}
func TestBusyOriginBacklogDoesNotHideReadySibling(t *testing.T) {
	c := NewCore()
	for i := 1; i <= 100000; i++ {
		put(t, c, uint64(i), "busy.a.test", "a.test", 0)
	}
	put(t, c, 100001, "ready.a.test", "a.test", 5)
	for _, strategy := range []Strategy{BreadthFirst, DepthFirst, HostDiverse, Adaptive} {
		rows, err := c.Window(strategy, 8, map[string]int{"busy.a.test": 0, "ready.a.test": 2})
		if err != nil || len(rows) != 1 || rows[0].ID != 100001 || c.originChecks != 2 || c.Len() != 100001 {
			t.Fatal(strategy, rows, c.originChecks, err, c.Len())
		}
	}
}
func TestCanonicalSiteRotationAndCreditBound(t *testing.T) {
	c := NewCore()
	for i := 1; i <= 1000; i++ {
		put(t, c, uint64(i), fmt.Sprintf("sub-%d.a.test", i), "a.test", 0)
	}
	put(t, c, 1001, "b.test", "b.test", 9)
	rows, err := c.Window(HostDiverse, 4, nil)
	if err != nil || len(rows) != 4 || rows[0].Site == rows[1].Site {
		t.Fatal(rows, err)
	}
	for _, row := range rows {
		if _, ok := c.Remove(row.ID); !ok {
			t.Fatal("work was lost")
		}
	}
}
func TestIdleHistoryDoesNotRemainInScheduler(t *testing.T) {
	c := NewCore()
	for i := 1; i <= 10000; i++ {
		host := fmt.Sprintf("site-%d.test", i)
		put(t, c, uint64(i), host, host, 0)
		c.Reward(host, true)
		c.Remove(uint64(i))
	}
	if c.Len() != 0 || len(c.origins) != 0 || len(c.sites) != 0 || len(c.siteOrder) != 0 || len(c.scores) > 4096 || len(c.originTurn) != 0 {
		t.Fatal("retained terminal history in active scheduler")
	}
}
func TestDuplicateImprovesPathAndNormalProvenanceWins(t *testing.T) {
	c := NewCore()
	w := Work{ID: 1, URL: "https://a.test/", Origin: "a.test", Site: "a.test", Depth: 8, Hops: 3, Repeated: true}
	if _, err := c.Add(w); err != nil {
		t.Fatal(err)
	}
	w.ID = 99
	w.Depth = 2
	w.Hops = 1
	w.Source = "https://source.test/"
	w.Repeated = false
	if added, err := c.Add(w); err != nil || added {
		t.Fatal(added, err)
	}
	rows, err := c.Window(BreadthFirst, 1, nil)
	if err != nil || len(rows) != 1 || rows[0].ID != 1 || rows[0].Depth != 2 || rows[0].Repeated || rows[0].Source != w.Source {
		t.Fatal(rows, err)
	}
}

func TestAdaptiveExplorationContinuesAcrossSmallWindows(t *testing.T) {
	c := NewCore()
	put(t, c, 1, "a.test", "a.test", 0)
	put(t, c, 2, "b.test", "b.test", 0)
	c.Reward("a.test", true)
	seenLow := false
	for i := 0; i < 10; i++ {
		rows, err := c.Window(Adaptive, 1, nil)
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		if rows[0].Site == "b.test" {
			seenLow = true
		}
	}
	if !seenLow {
		t.Fatal("single-candidate windows starved exploration")
	}
}
