package originfrontier

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

func TestOriginCleanupDeletedCursorAndUnrelatedWork(t *testing.T) {
	s, policy, _ := originTestStore(t)
	ctx := context.Background()
	for start := 0; start < 300; start += 100 {
		rows := []Work{}
		for n := start; n < start+100; n++ {
			rows = append(rows, Work{URL: fmt.Sprintf("http://blocked.test/%d", n), Origin: "http://blocked.test", Site: "blocked.test"})
		}
		if _, err := s.Offer(ctx, rows); err != nil {
			t.Fatal(err)
		}
	}
	good, err := s.Offer(ctx, []Work{{URL: "http://unrelated.test/", Origin: "http://unrelated.test", Site: "unrelated.test", Source: "http://blocked.test/source", Scope: "http://blocked.test/"}})
	if err != nil {
		t.Fatal(err)
	}
	output, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: good[0].URL}, EffectiveURI: "http://blocked.test/redirect", Success: true}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, good[0].ID, good[0].MessageID, []types.Message{output}); err != nil {
		t.Fatal(err)
	}
	match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
	if _, err = s.CleanupPage(ctx, 0, match, false); err == nil {
		t.Fatal("verification ignored matching records")
	}
	if _, err = policy.Trigger("http://blocked.test/", "synthetic", "crawl", "run", 0); err == nil {
		t.Fatal("missing block")
	}
	var cursor uint64
	deleted, rewritten, scanned := 0, 0, 0
	for {
		page, err := s.CleanupPage(ctx, cursor, match, true)
		if err != nil {
			t.Fatal(err)
		}
		if page.Scanned > 128 {
			t.Fatal("unbounded cleanup")
		}
		cursor = page.Cursor
		deleted += page.Deleted
		rewritten += page.Rewritten
		scanned += page.Scanned
		if page.Done {
			break
		}
	}
	if deleted != 300 || rewritten != 1 || scanned != 301 {
		t.Fatal(deleted, rewritten, scanned)
	}
	rows, err := s.ReadyPage(ctx, good[0].Origin, BreadthFirst, 128)
	if err != nil || len(rows) != 1 || rows[0].Work.ID != good[0].ID || rows[0].Work.Source != "" || rows[0].Work.Scope != "" || len(rows[0].Outputs) != 0 {
		t.Fatal(rows, err)
	}
	cursor = 0
	for {
		page, err := s.CleanupPage(ctx, cursor, match, false)
		if err != nil {
			t.Fatal(err)
		}
		cursor = page.Cursor
		if page.Done {
			break
		}
	}
	var origins int
	if err = s.read.QueryRow("SELECT count(*) FROM origins WHERE site='blocked.test'").Scan(&origins); err != nil || origins != 0 {
		t.Fatal(origins, err)
	}
}
