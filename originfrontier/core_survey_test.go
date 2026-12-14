package originfrontier

import (
	"fmt"
	"testing"
)

func TestSurveyIndexSharesAndFairBorrowing(t *testing.T) {
	c := NewCore()
	if e := c.enableClasses(); e != nil {
		t.Fatal(e)
	}
	if e := c.enableSurvey(); e != nil {
		t.Fatal(e)
	}
	setCoreSurveyShare(c, 30)
	for i := 0; i < 200; i++ {
		priority := 0
		if i >= 100 {
			priority = 2
		}
		w := Work{ID: uint64(i + 1), URL: fmt.Sprintf("http://site%d.test/page", i), Origin: fmt.Sprintf("http://site%d.test", i), Site: fmt.Sprintf("site%d.test", i), SurveyPriority: priority}
		if _, e := c.Add(w); e != nil {
			t.Fatal(e)
		}
	}
	probes := 0
	for i := 0; i < 100; i++ {
		rows, e := c.PeekClass(TrapSurvey, 1, map[string]int{}, 0, 1)
		if e != nil || len(rows) != 1 {
			t.Fatal(rows, e)
		}
		w := rows[0]
		if w.SurveyPriority > 0 {
			probes++
		}
		c.Advance(TrapSurvey, w)
		c.Remove(w.ID)
	}
	if probes != 70 {
		t.Fatal("investigation/exploration ratio", probes)
	}
	for c.Len() > 0 {
		rows, e := c.PeekClass(TrapSurvey, 1, map[string]int{}, 0, 1)
		if e != nil || len(rows) != 1 {
			t.Fatal("unused capacity was not borrowed", c.Len(), e)
		}
		c.Advance(TrapSurvey, rows[0])
		c.Remove(rows[0].ID)
	}
}

func TestSurveyFamiliesRotateBeforeSites(t *testing.T) {
	c := NewCore()
	if e := c.enableSurvey(); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 100; i++ {
		w := Work{ID: uint64(i + 1), URL: fmt.Sprintf("http://large%d.test/page", i), Origin: fmt.Sprintf("http://large%d.test", i), Site: fmt.Sprintf("large%d.test", i), SurveyPriority: 2, SurveyFamily: "large"}
		if _, e := c.Add(w); e != nil {
			t.Fatal(e)
		}
	}
	for i := 0; i < 20; i++ {
		w := Work{ID: uint64(101 + i), URL: fmt.Sprintf("http://small.test/page%d", i), Origin: "http://small.test", Site: "small.test", SurveyPriority: 2, SurveyFamily: "small"}
		if _, e := c.Add(w); e != nil {
			t.Fatal(e)
		}
	}
	counts := map[string]int{}
	for i := 0; i < 20; i++ {
		rows, e := c.Peek(trapSurveyInvestigate, 1, map[string]int{}, 1)
		if e != nil || len(rows) != 1 {
			t.Fatal(rows, e)
		}
		w := rows[0]
		counts[w.SurveyFamily]++
		c.Advance(TrapSurvey, w)
		c.Remove(w.ID)
	}
	if counts["large"] != 10 || counts["small"] != 10 {
		t.Fatal("family size changed admission share", counts)
	}
}
