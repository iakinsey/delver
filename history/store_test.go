package history

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	r, e := Open(path)
	require.NoError(t, e)
	defer r.Close()
	raw, e := io.ReadAll(r)
	require.NoError(t, e)
	return raw
}

func TestWriterRefreshReleasesReplacedFileBeforeAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	w, err := NewWriter(path, Options{})
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })
	require.NoError(t, w.Append([]byte("original synthetic text\n")))
	old := w.file
	require.NoError(t, w.Refresh())
	require.Same(t, old, w.file)
	require.NoError(t, Rewrite(context.Background(), path, func([]byte) ([]byte, bool, error) {
		return []byte("metadata only\n"), true, nil
	}))
	_, err = old.Stat()
	require.NoError(t, err, "a replaced inode remains open until explicitly refreshed")
	require.NoError(t, os.Rename(path, path+".held"))
	require.ErrorIs(t, w.Refresh(), os.ErrNotExist)
	_, err = old.Stat()
	require.NoError(t, err, "a failed refresh must remain retryable")
	require.NoError(t, os.Rename(path+".held", path))
	require.NoError(t, w.Refresh())
	_, err = old.Stat()
	require.ErrorIs(t, err, os.ErrClosed)
	require.NoError(t, w.Refresh())
	require.NoError(t, w.Append([]byte("subsequent metadata\n")))
	require.Equal(t, "metadata only\nsubsequent metadata\n", string(readAll(t, path)))
}

func TestCompressedHistoryOffsetsIdentityAndAppend(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.jsonl")
	w, e := NewWriter(p, Options{Enabled: true, SegmentBytes: 1 << 20})
	require.NoError(t, e)
	var expected bytes.Buffer
	var identity interface{}
	for i := 0; i < 70; i++ {
		line := []byte(strings.Repeat("synthetic record ", 3000) + "\n")
		require.NoError(t, w.Append(line))
		expected.Write(line)
		if i == 0 {
			r, e := Open(p)
			require.NoError(t, e)
			info, e := r.Stat()
			require.NoError(t, e)
			identity = info.Sys()
			r.Close()
		}
	}
	require.NoError(t, w.Close())
	require.True(t, Segmented(p))
	require.Equal(t, expected.Bytes(), readAll(t, p))
	r, e := Open(p)
	require.NoError(t, e)
	defer r.Close()
	info, e := r.Stat()
	require.NoError(t, e)
	require.Equal(t, expected.Len(), int(info.Size()))
	m, e := load(p)
	require.NoError(t, e)
	require.NotZero(t, m.Inode)
	_ = identity
	for _, offset := range []int64{0, 100, 1 << 20, (2 << 20) + 11, int64(expected.Len() - 50)} {
		_, e = r.Seek(offset, io.SeekStart)
		require.NoError(t, e)
		data := make([]byte, 32)
		_, e = io.ReadFull(r, data)
		require.NoError(t, e)
		require.Equal(t, expected.Bytes()[offset:offset+32], data)
	}
	w, e = NewWriter(p, Options{})
	require.NoError(t, e)
	require.NoError(t, w.Append([]byte("last\n")))
	require.NoError(t, w.Close())
	require.Equal(t, append(expected.Bytes(), []byte("last\n")...), readAll(t, p))
}
func TestLegacyConversionPreservesByteOffsetsAndCancels(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.jsonl")
	raw := []byte(strings.Repeat("{\"fixture\":true}\n", 160000))
	require.NoError(t, os.WriteFile(p, raw, 0600))
	r, e := Open(p)
	require.NoError(t, e)
	oldInfo, e := r.Stat()
	require.NoError(t, e)
	r.Close()
	ctx, cancel := context.WithCancel(context.Background())
	e = Convert(ctx, p, Options{SegmentBytes: 1 << 20}, func(int64) { cancel() })
	require.ErrorIs(t, e, context.Canceled)
	actual, e := os.ReadFile(p)
	require.NoError(t, e)
	require.Equal(t, raw, actual)
	files, e := filepath.Glob(p + ".segment-*")
	require.NoError(t, e)
	require.Empty(t, files)
	require.NoError(t, Convert(context.Background(), p, Options{SegmentBytes: 1 << 20}, nil))
	require.Equal(t, raw, readAll(t, p))
	r, e = Open(p)
	require.NoError(t, e)
	newInfo, e := r.Stat()
	require.NoError(t, e)
	require.Equal(t, oldInfo.Sys().(*syscall.Stat_t).Ino, newInfo.Sys().(*syscall.Stat_t).Ino)
	require.Equal(t, oldInfo.Size(), newInfo.Size())
	r.Close()
}
func TestPendingTransitionRecovery(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.jsonl")
	require.NoError(t, os.WriteFile(p, []byte("old\n"), 0600))
	info, e := os.Stat(p)
	require.NoError(t, e)
	m := fresh(info)
	m.Backup = "results.jsonl.history-source-fixture"
	require.NoError(t, atomicJSON(p+".history.pending", m))
	_, e = Open(p)
	require.Error(t, e)
	require.Contains(t, e.Error(), "pending")
	w, e := NewWriter(p, Options{})
	require.NoError(t, e)
	require.NoError(t, w.Append([]byte("next\n")))
	require.NoError(t, w.Close())
	require.Equal(t, []byte("next\n"), readAll(t, p))
	_, e = os.Stat(filepath.Join(filepath.Dir(p), m.Backup))
	require.True(t, os.IsNotExist(e))
}
func TestRewriteCompressedRecordsAndRemoveOldSegments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.jsonl")
	w, e := NewWriter(p, Options{})
	require.NoError(t, e)
	require.NoError(t, w.Append([]byte("{\"site\":\"good\",\"n\":18446744073709551615}\n{\"site\":\"drop\"}\n")))
	require.NoError(t, w.Convert(context.Background(), Options{}, nil))
	require.NoError(t, w.Close())
	before, e := load(p)
	require.NoError(t, e)
	transform := func(line []byte) ([]byte, bool, error) {
		if bytes.Contains(line, []byte("drop")) {
			return nil, true, nil
		}
		return line, false, nil
	}
	require.NoError(t, Rewrite(context.Background(), p, transform))
	require.Equal(t, []byte("{\"site\":\"good\",\"n\":18446744073709551615}\n"), readAll(t, p))
	after, e := load(p)
	require.NoError(t, e)
	require.Equal(t, before.Generation+1, after.Generation)
	for _, s := range before.Segments {
		_, e = os.Stat(filepath.Join(filepath.Dir(p), s.Name))
		require.True(t, os.IsNotExist(e))
	}
	raw, e := os.ReadFile(p + ".history.json")
	require.NoError(t, e)
	require.NoError(t, Rewrite(context.Background(), p, transform))
	same, e := os.ReadFile(p + ".history.json")
	require.NoError(t, e)
	require.Equal(t, raw, same)
}
func TestCompressedChecksumAndManifestValidation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.jsonl")
	require.NoError(t, os.WriteFile(p, []byte("fixture\n"), 0600))
	require.NoError(t, Convert(context.Background(), p, Options{}, nil))
	m, e := load(p)
	require.NoError(t, e)
	s := filepath.Join(filepath.Dir(p), m.Segments[0].Name)
	raw, e := os.ReadFile(s)
	require.NoError(t, e)
	raw[len(raw)-1] ^= 1
	require.NoError(t, os.WriteFile(s, raw, 0600))
	r, e := Open(p)
	require.NoError(t, e)
	_, e = io.ReadAll(r)
	require.Error(t, e)
	r.Close()
	m.Segments[0].Name = "../outside"
	raw, e = json.Marshal(m)
	require.NoError(t, e)
	require.NoError(t, os.WriteFile(p+".history.json", raw, 0600))
	_, e = Open(p)
	require.Error(t, e)
}

func TestConversionResumesVerifiedClosedSegments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	raw := []byte(strings.Repeat("{\"synthetic\":\"record\"}\n", 170000))
	require.NoError(t, os.WriteFile(path, raw, 0600))
	ctx, cancel := context.WithCancel(context.Background())
	e := Convert(ctx, path, Options{SegmentBytes: 1 << 20}, func(n int64) {
		if n > 1500000 {
			cancel()
		}
	})
	require.ErrorIs(t, e, context.Canceled)
	cp, e := loadConversion(path)
	require.NoError(t, e)
	require.NotNil(t, cp)
	require.NotEmpty(t, cp.Checksums)
	old := cp.Next.Segments[0]
	info, e := os.Stat(filepath.Join(filepath.Dir(path), old.Name))
	require.NoError(t, e)
	var initial int64
	require.NoError(t, Convert(context.Background(), path, Options{SegmentBytes: 1 << 20}, func(n int64) {
		if initial == 0 {
			initial = n
		}
	}))
	require.Equal(t, cp.Next.ActiveStart-cp.OriginalStart, initial)
	same, e := os.Stat(filepath.Join(filepath.Dir(path), old.Name))
	require.NoError(t, e)
	require.Equal(t, info.ModTime(), same.ModTime())
	require.Equal(t, raw, readAll(t, path))
	_, e = os.Stat(path + ".history.conversion.json")
	require.True(t, os.IsNotExist(e))
}
func TestConversionAbortsOnWriteFenceAndPreservesSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	raw := []byte(strings.Repeat("{\"fixture\":true}\n", 100000))
	require.NoError(t, os.WriteFile(path, raw, 0600))
	e := Convert(context.Background(), path, Options{SegmentBytes: 1 << 20, BeforeCommit: func() error { return io.ErrClosedPipe }}, nil)
	require.ErrorIs(t, e, io.ErrClosedPipe)
	require.Equal(t, raw, readAll(t, path))
	cp, e := loadConversion(path)
	require.NoError(t, e)
	require.Nil(t, cp)
	files, e := filepath.Glob(path + ".segment-*")
	require.NoError(t, e)
	require.Empty(t, files)
}
func TestNewWritesInvalidateUncommittedConversion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	raw := []byte(strings.Repeat("{\"fixture\":true}\n", 170000))
	require.NoError(t, os.WriteFile(path, raw, 0600))
	ctx, cancel := context.WithCancel(context.Background())
	require.ErrorIs(t, Convert(ctx, path, Options{SegmentBytes: 1 << 20}, func(n int64) {
		if n > 1500000 {
			cancel()
		}
	}), context.Canceled)
	w, e := NewWriter(path, Options{})
	require.NoError(t, e)
	require.NoError(t, w.Append([]byte("new\n")))
	require.NoError(t, w.Close())
	require.Equal(t, append(raw, []byte("new\n")...), readAll(t, path))
	cp, e := loadConversion(path)
	require.NoError(t, e)
	require.Nil(t, cp)
}

func TestConversionCrashBoundariesPreserveOriginalStream(t *testing.T) {
	for _, stage := range []string{"pending", "renamed", "active_created", "manifest_installed"} {
		t.Run(stage, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "results.jsonl")
			raw := []byte("{\"synthetic\":true}\n{\"number\":18446744073709551615}\n")
			require.NoError(t, os.WriteFile(path, raw, 0600))
			info, e := os.Stat(path)
			require.NoError(t, e)
			next := fresh(info)
			next.ActiveStart = int64(len(raw))
			next.Backup = "results.jsonl.history-source-fixture"
			name := "results.jsonl.segment-fixture.gz"
			f, e := os.Create(filepath.Join(filepath.Dir(path), name))
			require.NoError(t, e)
			z := gzip.NewWriter(f)
			_, e = z.Write(raw)
			require.NoError(t, e)
			require.NoError(t, z.Close())
			require.NoError(t, f.Sync())
			require.NoError(t, f.Close())
			next.Segments = []Segment{{Name: name, Bytes: int64(len(raw))}}
			require.NoError(t, atomicJSON(path+".history.pending", next))
			if stage != "pending" {
				require.NoError(t, os.Rename(path, filepath.Join(filepath.Dir(path), next.Backup)))
			}
			if stage == "active_created" || stage == "manifest_installed" {
				require.NoError(t, os.WriteFile(path, nil, 0600))
			}
			if stage == "manifest_installed" {
				require.NoError(t, os.Rename(path+".history.pending", path+".history.json"))
			}
			w, e := NewWriter(path, Options{})
			require.NoError(t, e)
			require.NoError(t, w.Append([]byte("next\n")))
			require.NoError(t, w.Close())
			require.Equal(t, append(raw, []byte("next\n")...), readAll(t, path))
			_, e = os.Stat(filepath.Join(filepath.Dir(path), next.Backup))
			require.True(t, os.IsNotExist(e))
		})
	}
}

func TestTwoSupportedWritersFollowActiveFileReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	a, e := NewWriter(path, Options{Enabled: true, SegmentBytes: 1 << 20})
	require.NoError(t, e)
	b, e := NewWriter(path, Options{})
	require.NoError(t, e)
	first := []byte(strings.Repeat("a", 900000) + "\n")
	second := []byte(strings.Repeat("b", 200000) + "\n")
	require.NoError(t, a.Append(first))
	require.NoError(t, a.Append(second))
	require.True(t, Segmented(path))
	require.NoError(t, b.Append([]byte("last\n")))
	require.NoError(t, a.Append([]byte("next\n")))
	require.NoError(t, a.Close())
	require.NoError(t, b.Close())
	expected := append(append(append([]byte{}, first...), second...), []byte("last\nnext\n")...)
	require.Equal(t, expected, readAll(t, path))
}
func TestConversionStopsAtChangedPolicyAndRemovesPartialCopies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	raw := []byte(strings.Repeat("{\"synthetic\":true}\n", 180000))
	require.NoError(t, os.WriteFile(path, raw, 0600))
	var copied int64
	e := Convert(context.Background(), path, Options{SegmentBytes: 1 << 20, BeforeCommit: func() error {
		if copied > 1250000 {
			return io.ErrClosedPipe
		}
		return nil
	}}, func(n int64) { copied = n })
	require.ErrorIs(t, e, io.ErrClosedPipe)
	require.Less(t, copied, int64(2<<20))
	require.Equal(t, raw, readAll(t, path))
	cp, e := loadConversion(path)
	require.NoError(t, e)
	require.Nil(t, cp)
	files, e := filepath.Glob(path + ".segment-*")
	require.NoError(t, e)
	require.Empty(t, files)
}
func TestHistoryReaderRejectsSpecialFilesWithoutOpeningThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	require.NoError(t, syscall.Mkfifo(path, 0600))
	_, e := Open(path)
	require.Error(t, e)
}
