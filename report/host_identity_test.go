package report

import (
	"context"
	"path/filepath"
	"testing"
)

func TestHostIdentityIsNotReusedForSameNameAfterPurge(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "report.sqlite")
	s, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	if err = s.Discover(ctx, []URL{{URI: "http://a.test/a"}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.Search(ctx, "a.test", "", 20)
	if err != nil || len(before) != 1 {
		t.Fatal(before, err)
	}
	if err = s.PurgeSite(ctx, "a.test"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Discover(ctx, []URL{{URI: "http://a.test/new"}}); err != nil {
		t.Fatal(err)
	}
	after, err := s.Search(ctx, "a.test", "", 20)
	if err != nil || len(after) != 1 || after[0].ID <= before[0].ID {
		t.Fatal("host incarnation reused", before, after, err)
	}
}
