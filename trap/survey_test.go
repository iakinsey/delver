package trap

import "testing"

func TestSurveyReservationsReplayAndDoNotSpendRetries(t *testing.T) {
	var b SurveyBudget
	var ok bool
	var e error
	b, ok, e = b.Reserve("delivery", 2)
	if !ok || e != nil {
		t.Fatal(b, ok, e)
	}
	for i := 0; i < 20; i++ {
		b, ok, e = b.Reserve("delivery", 2)
		if !ok || e != nil || b.Used != 1 {
			t.Fatal("retry spent credit", b, e)
		}
	}
	b, e = b.Complete("delivery", "first", 10)
	if e != nil {
		t.Fatal(e)
	}
	b, ok, e = b.Reserve("delivery", 2)
	if !ok || b.Used != 1 {
		t.Fatal("completed replay spent credit", b, e)
	}
	b, ok, e = b.Reserve("second", 2)
	if !ok || e != nil {
		t.Fatal(b, e)
	}
	b, ok, e = b.Reserve("third", 2)
	if ok || b.Status != "budget_exhausted" {
		t.Fatal(b, e)
	}
	if _, e = b.Reset(2); e == nil {
		t.Fatal("reset forgot in-flight work")
	}
	b = b.CancelReservation("second")
	if b.Used != 1 || len(b.Outstanding) != 0 {
		t.Fatal(b)
	}
}
func TestSurveyCharacterizationAndBorrowingTurns(t *testing.T) {
	b := SurveyBudget{}
	for i := 0; i < 3; i++ {
		id := string(rune('a' + i))
		b, _, _ = b.Reserve(id, 20)
		b, _ = b.Complete(id, "unchanged", 2)
	}
	if b.Status != "sample_complete" {
		t.Fatal(b)
	}
	for _, share := range []int{1, 10, 30, 50, 99} {
		investigate := 0
		for i := uint64(0); i < 100; i++ {
			if SurveyInvestigation(i, share) {
				investigate++
			}
		}
		if investigate != 100-share {
			t.Fatal(share, investigate)
		}
	}
}
