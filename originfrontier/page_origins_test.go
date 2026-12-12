package originfrontier

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestPageOriginHeadsAdvanceAndPurgeAtomically(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	p, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "pages.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	a := Work{URL: "http://a.test/", Origin: "http://a.test", Site: "a.test"}
	b := Work{URL: "http://b.test/", Origin: "http://b.test", Site: "b.test"}
	first, err := p.Append(ctx, "one", []Work{a, b})
	if err != nil {
		t.Fatal(err)
	}
	a.URL += "second"
	second, err := p.Append(ctx, "two", []Work{a})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Complete(ctx, first.Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	heads, err := p.ReadyOriginHeads(ctx, PageOriginHead{}, 128)
	if err != nil || len(heads) != 2 || heads[0].Sequence != second.Sequence || heads[1].Sequence != first.Sequence {
		t.Fatal(heads, err)
	}
	match := func(raw string) bool { return raw == b.URL || raw == b.Origin }
	if _, _, _, _, _, err = p.Cleanup(ctx, 0, match, true); err != nil {
		t.Fatal(err)
	}
	heads, err = p.ReadyOriginHeads(ctx, PageOriginHead{}, 128)
	if err != nil || len(heads) != 1 || heads[0].Origin != a.Origin {
		t.Fatal("purged origin remained", heads, err)
	}
	if _, err = p.Complete(ctx, second.Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	heads, err = p.ReadyOriginHeads(ctx, PageOriginHead{}, 128)
	if err != nil || len(heads) != 0 {
		t.Fatal(heads, err)
	}
}

func TestPageOriginMigrationRollsBackAndResumes(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pages.sqlite")
	open := func() *PageEvents {
		p, err := OpenPageEvents(ctx, path, "owner", allTestBuckets(), 4, policy)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := open()
	for n := 0; n < 3; n++ {
		var work []Work
		for i := 0; i < 128; i++ {
			host := fmt.Sprintf("s%d.test", i%4)
			work = append(work, Work{URL: fmt.Sprintf("http://%s/%d/%d", host, n, i), Origin: "http://" + host, Site: host})
		}
		if _, err := p.Append(ctx, fmt.Sprint(n), work); err != nil {
			t.Fatal(err)
		}
	}
	// Reproduce a closed format-6 fixture which has URL pages but no directory.
	if err := p.transact(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("DROP TABLE page_origin_refs;DROP TABLE page_origin_heads;DROP TABLE page_origin_migration;UPDATE page_format SET version=6")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p.Close()
	p = open()
	defer func() { p.Close() }()
	if err := p.transact(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TRIGGER stop_migration BEFORE UPDATE ON page_origin_migration BEGIN SELECT RAISE(ABORT,'injected migration failure');END;")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.BuildOriginDirectory(ctx); err == nil {
		t.Fatal("injected commit failure ignored")
	}
	if heads, err := p.ReadyOriginHeads(ctx, PageOriginHead{}, 128); err != nil || len(heads) != 0 {
		t.Fatal("partial migration committed", heads, err)
	}
	if err := p.transact(ctx, func(tx *sql.Tx) error { _, err := tx.Exec("DROP TRIGGER stop_migration"); return err }); err != nil {
		t.Fatal(err)
	}
	ready, err := p.BuildOriginDirectory(ctx)
	if err != nil || ready {
		t.Fatal("unbounded migration", ready, err)
	}
	// Persisted cursor must survive an owning-process restart.
	p.Close()
	p = open()
	for i := 0; i < 4 && !ready; i++ {
		ready, err = p.BuildOriginDirectory(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !ready {
		t.Fatal("migration did not finish")
	}
	heads, err := p.ReadyOriginHeads(ctx, PageOriginHead{}, 128)
	if err != nil || len(heads) != 4 {
		t.Fatal(heads, err)
	}
	counts, err := p.Counters(ctx)
	if err != nil || counts["pending"] != 384 {
		t.Fatal("migration changed work", counts, err)
	}
}

func TestPageOriginDelayedHeadDoesNotHideReadyWork(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	p, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "pages.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	future := Work{URL: "http://shared.test/later", Origin: "http://shared.test", Site: "shared.test", ReadyAt: 1 << 62}
	if _, err = p.Append(ctx, "future", []Work{future}); err != nil {
		t.Fatal(err)
	}
	immediate := future
	immediate.URL = "http://shared.test/now"
	immediate.ReadyAt = 0
	now, err := p.Append(ctx, "now", []Work{immediate})
	if err != nil {
		t.Fatal(err)
	}
	heads, err := p.ReadyOriginHeads(ctx, PageOriginHead{}, 32)
	if err != nil || len(heads) != 1 || heads[0].Sequence != now.Sequence {
		t.Fatal("delayed prefix hid ready page", heads, err)
	}
	if _, err = p.Complete(ctx, now.Sequence, []int{0}); err != nil {
		t.Fatal(err)
	}
	heads, err = p.ReadyOriginHeads(ctx, PageOriginHead{}, 32)
	if err != nil || len(heads) != 0 {
		t.Fatal("delayed work admitted early", heads, err)
	}
}

func TestPageReadyDirectoryUsesBoundedRangeSeek(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	p, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "pages.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	err = p.view(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+readyOriginHeadSQL, HostDiverse, 0, "", int64(1<<62), 32)
		if err != nil {
			return err
		}
		defer rows.Close()
		var plan string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
				return err
			}
			plan += detail + "\n"
		}
		if !strings.Contains(plan, "SEARCH page_origin_heads USING INDEX page_origin_head_ready") || strings.Contains(plan, "TEMP B-TREE") {
			t.Fatal("origin refill lost its bounded range seek", plan)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPageExpiredDelayJoinsReadyStream(t *testing.T) {
	_, policy, _ := originTestStore(t)
	ctx := context.Background()
	p, err := OpenPageEvents(ctx, filepath.Join(t.TempDir(), "pages.sqlite"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	delayed := Work{URL: "http://shared.test/retry", Origin: "http://shared.test", Site: "shared.test", ReadyAt: 1 << 62}
	first, err := p.Append(ctx, "retry", []Work{delayed})
	if err != nil {
		t.Fatal(err)
	}
	ready := delayed
	ready.URL = "http://shared.test/new"
	ready.ReadyAt = 0
	second, err := p.Append(ctx, "new", []Work{ready})
	if err != nil {
		t.Fatal(err)
	}
	heads, err := p.ReadyOriginHeads(ctx, PageOriginHead{}, 32)
	if err != nil || len(heads) != 1 || heads[0].Sequence != second.Sequence {
		t.Fatal(heads, err)
	}
	if err = p.PromoteDueOrigins(ctx, 1<<62); err != nil {
		t.Fatal(err)
	}
	heads, err = p.ReadyOriginHeads(ctx, PageOriginHead{}, 32)
	if err != nil || len(heads) != 1 || heads[0].Sequence != first.Sequence {
		t.Fatal("due retry hidden behind ready work", heads, err)
	}
}
