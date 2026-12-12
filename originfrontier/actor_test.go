package originfrontier

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestOwnerConcurrentSendersAndCancellation(t *testing.T) {
	a := NewActor(8)
	ctx := context.Background()
	defer a.Stop(ctx)
	var wg sync.WaitGroup
	failures := make(chan error, 32)
	for n := 0; n < 32; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for i := 1; i <= 32; i++ {
				id := uint64(n*32 + i)
				site := fmt.Sprintf("site-%d.test", n)
				_, err := a.Offer(ctx, []Work{{ID: id, URL: fmt.Sprintf("https://%s/%d", site, id), Origin: site, Site: site, Depth: n % 4}})
				if err != nil {
					failures <- err
					return
				}
			}
		}(n)
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := a.Window(canceled, BreadthFirst, 128, nil); err == nil {
		t.Fatal("cancellation ignored")
	}
	seen := map[uint64]bool{}
	for len(seen) < 1024 {
		rows, err := a.Window(ctx, BreadthFirst, 128, nil)
		if err != nil || len(rows) == 0 {
			t.Fatal(rows, err)
		}
		ids := make([]uint64, len(rows))
		for i, row := range rows {
			if seen[row.ID] {
				t.Fatal("duplicate", row.ID)
			}
			seen[row.ID] = true
			ids[i] = row.ID
		}
		if _, err = a.Remove(ctx, ids); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Offer(ctx, []Work{{ID: 99999, URL: "https://x.test/", Origin: "x.test", Site: "x.test"}}); err != ErrClosed {
		t.Fatal(err)
	}
}
