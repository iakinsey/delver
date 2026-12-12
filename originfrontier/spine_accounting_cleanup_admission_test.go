package originfrontier

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
)

// A retained-history read must not own the shard mutation mailbox. The
// barrier models a blocked cold scan, rather than relying on filesystem speed.
func TestColdReceiptInspectionDoesNotBlockUnrelatedDurableEffects(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	s, err := OpenSpineStore(filepath.Join(t.TempDir(), "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(t.TempDir(), "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err := s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if _, err := s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: fmt.Sprint(i), Edges: []report.URL{{URI: fmt.Sprintf("http://retained.test/%d", i)}}}); err != nil {
			t.Fatal(err)
		}
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	first := true
	go func() {
		_, _, _, err := (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, func(string) bool {
			if first {
				first = false
				close(entered)
				<-release
			}
			return false
		}, true)
		finished <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("scan did not enter")
	}
	writeDone := make(chan error, 1)
	go func() {
		_, err := s.CommitEffects(ctx, NativeEffects{AccountURLs: true, Identity: "unrelated", Edges: []report.URL{{URI: "http://unrelated.test/"}}})
		writeDone <- err
	}()
	var writeErr error
	blocked := false
	select {
	case writeErr = <-writeDone:
	case <-time.After(500 * time.Millisecond):
		blocked = true
	}
	close(release)
	if blocked {
		writeErr = <-writeDone
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if writeErr != nil {
		t.Fatal("retained-history inspection blocked an unrelated owner commit", writeErr)
	}
	if blocked {
		t.Fatal("retained-history inspection owned the mutation mailbox")
	}
}

func TestConcurrentColdReceiptDeletionRevalidatesAndSubtractsOnce(t *testing.T) {
	ctx := context.Background()
	_, policy, _ := originTestStore(t)
	root := t.TempDir()
	s, err := OpenSpineStore(filepath.Join(root, "spine"), "owner", allTestBuckets(), 4, policy)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	receiver, err := report.Open(filepath.Join(root, "report.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	receiver.SetProtection(policy)
	if err = s.bindURLAccountingProjection(receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	input := NativeEffects{AccountURLs: true, Identity: "baseline", Edges: []report.URL{{URI: "http://allowed.test/"}}}
	for i := 0; i < 8; i++ {
		uri := fmt.Sprintf("http://blocked.test/%d", i)
		input.Edges = append(input.Edges, report.URL{URI: uri})
		input.Visited = append(input.Visited, uri)
	}
	if _, err = s.CommitEffects(ctx, input); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
		t.Fatal(err)
	}
	if _, err = policy.Trigger("http://blocked.test/0", "synthetic", "crawl", "run", 0); !errors.Is(err, protection.ErrBlocked) {
		t.Fatal(err)
	}
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	match := func(uri string) bool { return strings.Contains(uri, "blocked.test") }
	go func() {
		first := true
		_, _, _, err := (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, func(uri string) bool {
			if first {
				first = false
				close(entered)
				<-release
			}
			return match(uri)
		}, true)
		finished <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("scan did not enter")
	}
	second := make(chan error, 1)
	go func() {
		_, _, _, err := (&SpinePageBackend{Store: s}).CleanupURLAccounting(ctx, 0, match, true)
		second <- err
	}()
	var secondErr error
	blocked := false
	select {
	case secondErr = <-second:
	case <-time.After(2 * time.Second):
		blocked = true
	}
	close(release)
	if blocked {
		secondErr = <-second
	}
	if firstErr := <-finished; firstErr != nil {
		t.Fatal(firstErr)
	}
	if blocked || secondErr != nil {
		t.Fatal("independent cleanup blocked", blocked, secondErr)
	}
	for i := 0; i < 4; i++ {
		if _, _, err = s.ProjectReportPass(ctx, receiver, "native/one"); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := receiver.Counts(ctx)
	if err != nil || counts.Known != 1 || counts.Visited != 0 {
		t.Fatal("duplicate subtraction", counts, err)
	}
	native, err := s.readURLCounts(ctx, "")
	if err != nil || native.Known != 1 || native.Visited != 0 {
		t.Fatal(native, err)
	}
}
