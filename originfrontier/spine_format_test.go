package originfrontier

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

func TestSpineGroupedFormatFenceNeverDowngradesNewFeature(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, e := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	event, e := s.CommitEffects(ctx, NativeEffects{Identity: "old", Visited: []string{"http://site.test/"}})
	if e != nil {
		t.Fatal(e)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	normal := make(chan error, 1)
	go func() {
		normal <- s.submit(ctx, spineRequest{groupable: true, apply: func(_ *spineView, b *pebble.Batch) error {
			if e := s.requireFormat(b, 6); e != nil {
				return e
			}
			close(entered)
			<-release
			return nil
		}}).err
	}()
	<-entered
	gc := make(chan error, 1)
	go func() { _, _, e := s.RetireReportEffects(ctx, event.Sequence); gc <- e }()
	deadline := time.Now().Add(time.Second)
	for len(s.retirements) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(s.retirements) != 1 {
		close(release)
		t.Fatal("retirement did not reach existing mailbox")
	}
	close(release)
	if e := <-normal; e != nil {
		t.Fatal(e)
	}
	if e := <-gc; e != nil {
		t.Fatal(e)
	}
	raw, c, e := s.db.Get([]byte("format"))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	if string(raw) != "resident-spine-6" {
		t.Fatal("retirement overrode stronger fence", string(raw))
	}
}
