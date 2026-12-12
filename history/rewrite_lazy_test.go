package history

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
)

func TestLiveUnchangedPlainHistoryCreatesNoReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	raw := bytes.Repeat([]byte("{\"keep\":true}\n\n"), 4096)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(path)
	checks := 0
	err := RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) { return line, false, nil }, func(int64) {
		checks++
		matches, err := filepath.Glob(path + ".history-rewrite-*")
		if err != nil || len(matches) != 0 {
			t.Errorf("unchanged scan allocated replacement storage: %v %v", matches, err)
		}
	})
	after, _ := os.Stat(path)
	if err != nil || checks == 0 || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged history was rewritten", err, checks)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("unchanged bytes were altered", err)
	}
}

func TestLiveLazyPrefixPreservesTransformAndWhitespaceSemantics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	if err := os.WriteFile(path, []byte("\n{\"one\":1}\n\n{\"two\":2}\n{\"drop\":true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) {
		calls++
		if bytes.Contains(line, []byte("drop")) {
			return nil, true, nil
		}
		return line, false, nil
	}, nil)
	got, readErr := os.ReadFile(path)
	if err != nil || readErr != nil || calls != 3 || string(got) != "{\"one\":1}\n{\"two\":2}\n" {
		t.Fatal("prefix was transformed twice or whitespace handling changed", calls, string(got), err, readErr)
	}
}

func TestLiveLazyRewritePreservesOutputBeforeFirstReportedChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	if err := os.WriteFile(path, []byte("{\"first\":true}\n{\"second\":true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) {
		if bytes.Contains(line, []byte("first")) {
			// Preserve the previous writer's behavior even for a callback that
			// transforms bytes without reporting a change on this record.
			return []byte("{\"replacement\":true}\n"), false, nil
		}
		return nil, true, nil
	}, nil)
	got, readErr := os.ReadFile(path)
	if err != nil || readErr != nil || string(got) != "{\"replacement\":true}\n" {
		t.Fatal("lazy copy lost an earlier transform", string(got), err, readErr)
	}
}

func TestLiveLazyTailChangeCopiesPrefixWithoutBlockingAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	prefix := bytes.Repeat([]byte("{\"keep\":true,\"padding\":\"synthetic\"}\n"), 4096)
	if err := os.WriteFile(path, prefix, 0600); err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var first sync.Once
	stage := 0
	err = RewriteLive(context.Background(), path, func(line []byte) ([]byte, bool, error) {
		if bytes.Contains(line, []byte("drop")) {
			return nil, true, nil
		}
		return line, false, nil
	}, func(n int64) {
		if n != 4096 {
			return
		}
		if stage == 0 {
			first.Do(func() {
				stage = 1
				if err := w.Append([]byte("{\"drop\":true}\n")); err != nil {
					t.Error(err)
				}
			})
		} else if stage == 1 {
			stage = 2
			if err := w.Append([]byte("{\"tail\":true}\n")); err != nil {
				t.Error(err)
			}
		}
	})
	got, readErr := os.ReadFile(path)
	want := append(bytes.Clone(prefix), []byte("{\"tail\":true}\n")...)
	if err != nil || readErr != nil || stage != 2 || !bytes.Equal(got, want) {
		t.Fatal("tail or append progress was lost", err, readErr, stage, len(got), len(want))
	}
}

func TestLivePlainRewriteRefusesInsufficientWorkspaceBeforeCopying(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	var fs syscall.Statfs_t
	if err := syscall.Statfs(filepath.Dir(path), &fs); err != nil {
		t.Fatal(err)
	}
	// A sparse synthetic tail exercises the size preflight without allocating
	// the working set, filling the filesystem, or reading a huge fixture.
	size := int64(uint64(fs.Bavail)*uint64(fs.Bsize)) + 1<<20
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	first := []byte("{\"drop\":true}\n")
	if _, err = f.Write(first); err == nil {
		err = f.Truncate(size)
	}
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	err = RewriteLive(context.Background(), path, func([]byte) ([]byte, bool, error) { return nil, true, nil }, nil)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatal("rewrite did not report its workspace requirement", err)
	}
	info, statErr := os.Stat(path)
	if statErr != nil || info.Size() != size {
		t.Fatal("failed rewrite changed its source", statErr)
	}
	matches, globErr := filepath.Glob(path + ".history-rewrite-*")
	if globErr != nil || len(matches) != 0 {
		t.Fatal("failed rewrite retained an incomplete replacement", matches, globErr)
	}
}
