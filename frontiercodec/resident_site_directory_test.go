package frontiercodec

import (
	"context"
	"fmt"
	"testing"
)

func TestResidentSiteDirectorySeeksPastLargePrefixAndKeepsSiblingHeadOrdering(t *testing.T) {
	ctx := context.Background()
	var initial []ResidentChange
	for i := 0; i < 2000; i++ {
		initial = append(initial, residentLifecycleChange(t, int64(i+1), fmt.Sprintf("https://site-%04d.test/", i), "pending"))
	}
	r, finish := residentFixture(t, initial, nil)
	defer finish()
	visited := 0
	heads, err := r.SelectAfterAt(ctx, "h", "site-1900.test", 0, 1, 1, 1, func(string) bool { visited++; return true })
	if err != nil || len(heads) != 1 || heads[0].Site != "site-1901.test" || visited != 1 {
		t.Fatal("host continuation scanned old prefix", heads, visited, err)
	}
	heads, err = r.SelectAfterAt(ctx, "h", "site-1999.test", 0, 1, 1, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].Site != "site-0000.test" {
		t.Fatal("site continuation did not wrap", heads, err)
	}
}
func TestResidentSiteDirectoryPrefersShallowerSiblingAndUpdatesRemovedHead(t *testing.T) {
	ctx := context.Background()
	deep := residentLifecycleChange(t, 1, "https://a.example.test/", "pending")
	record, err := CandidateFromPending(deep.Row)
	if err != nil {
		t.Fatal(err)
	}
	record.Candidate.Request.Depth = 10
	deep.Row, err = CandidatePending(record)
	if err != nil {
		t.Fatal(err)
	}
	shallow := residentLifecycleChange(t, 2, "https://z.example.test/", "pending")
	other := residentLifecycleChange(t, 3, "https://a.example.test/second", "pending")
	r, finish := residentFixture(t, []ResidentChange{deep, shallow, other}, nil)
	defer finish()
	heads, err := r.SelectAfterAt(ctx, "h", "", 0, 1, 1, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 2 {
		t.Fatal("origin spelling replaced within-site traversal order", heads, err)
	}
	reserved := residentLifecycleChange(t, 2, shallow.Row.URI, "reserved")
	if err = r.Apply(ctx, "reserve-shallow", []ResidentChange{reserved}); err != nil {
		t.Fatal(err)
	}
	heads, err = r.SelectAfterAt(ctx, "h", "", 0, 1, 1, 1, func(string) bool { return true })
	if err != nil || len(heads) != 1 || heads[0].ID != 3 {
		t.Fatal("site directory did not refresh changed head", heads, err)
	}
}
