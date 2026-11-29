package history

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// RewriteLive sanitizes a stable prefix while the existing active file continues
// accepting appends. Only a record-aligned tail and the durable swap hold the
// path lock. Compression rotation is deferred, not disabled, during the pass.
// The caller must fence excluded writes before starting this operation.
func RewriteLive(ctx context.Context, path string, transform func([]byte) ([]byte, bool, error), progress func(int64), fences ...func() error) error {
	mu := pathLock(path)
	mu.Lock()
	locked := true
	key, _ := filepath.Abs(path)
	if _, loaded := liveRewrites.LoadOrStore(key, struct{}{}); loaded {
		mu.Unlock()
		return fmt.Errorf("history cleanup in progress")
	}
	defer func() {
		if !locked {
			mu.Lock()
		}
		liveRewrites.Delete(key)
		mu.Unlock()
	}()
	if err := recoverPending(path); err != nil {
		return err
	}
	if err := discardConversionLocked(path); err != nil {
		return err
	}
	if err := cleanOrphans(path); err != nil {
		return err
	}
	reader, err := openLocked(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer reader.Close()
	before := reader.info
	current, err := load(path)
	if err != nil {
		return err
	}
	var plain *os.File
	var compressed *gzip.Writer
	var segment *os.File
	var segmentName string
	var segmentBytes int64
	var totalBytes int64
	created := []string{}
	next := *reader.m
	next.Segments = nil
	next.ActiveStart = 0
	next.Generation++
	next.Obsolete = nil
	if current != nil {
		for _, s := range current.Segments {
			next.Obsolete = append(next.Obsolete, s.Name)
		}
	}
	next.Backup = fmt.Sprintf("%s.history-source-%d", filepath.Base(path), time.Now().UnixNano())
	committed := false
	defer func() {
		if compressed != nil {
			compressed.Close()
		}
		if segment != nil {
			segment.Close()
		}
		if plain != nil {
			plain.Close()
		}
		if !committed {
			if _, e := os.Stat(path + ".history.pending"); os.IsNotExist(e) {
				for _, name := range created {
					os.Remove(name)
				}
			}
		}
	}()
	if current == nil {
		plain, err = os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".history-rewrite-")
		if err != nil {
			return err
		}
		created = append(created, plain.Name())
	}
	closeSegment := func() error {
		if compressed == nil {
			return nil
		}
		if e := compressed.Close(); e != nil {
			return e
		}
		compressed = nil
		if e := segment.Sync(); e != nil {
			return e
		}
		if e := segment.Close(); e != nil {
			return e
		}
		segment = nil
		next.Segments = append(next.Segments, Segment{segmentName, next.ActiveStart, segmentBytes})
		next.ActiveStart += segmentBytes
		segmentBytes = 0
		return nil
	}
	write := func(raw []byte) error {
		if len(raw) == 0 {
			return nil
		}
		if raw[len(raw)-1] != '\n' {
			return fmt.Errorf("history rewrite output is not record aligned")
		}
		if plain != nil {
			_, e := plain.Write(raw)
			return e
		}
		if compressed == nil {
			segmentName = fmt.Sprintf("%s.rewrite-%d-%020d.gz", filepath.Base(path), time.Now().UnixNano(), next.ActiveStart)
			name := filepath.Join(filepath.Dir(path), segmentName)
			segment, err = os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			created = append(created, name)
			compressed, err = gzip.NewWriterLevel(segment, gzip.BestSpeed)
			if err != nil {
				return err
			}
		}
		if _, e := compressed.Write(raw); e != nil {
			return e
		}
		segmentBytes += int64(len(raw))
		if segmentBytes >= 8<<20 {
			return closeSegment()
		}
		return nil
	}
	var records, readBytes, syncedBytes int64
	changed := false
	copyPrefix := func(limit int64) error {
		reader.size = limit
		b := bufio.NewReaderSize(reader, 64<<10)
		for readBytes < limit {
			if e := ctx.Err(); e != nil {
				return e
			}
			line, e := ReadLine(b)
			if e != nil && e != io.EOF {
				return e
			}
			if len(line) == 0 {
				return io.ErrUnexpectedEOF
			}
			if line[len(line)-1] != '\n' {
				return fmt.Errorf("uncommitted historical tail prevents cleanup")
			}
			readBytes += int64(len(line))
			if readBytes > limit {
				return fmt.Errorf("history source boundary changed")
			}
			if len(bytes.TrimSpace(line)) > 0 {
				clean, diff, e := transform(line)
				if e != nil {
					return e
				}
				changed = changed || diff
				if e = write(clean); e != nil {
					return e
				}
			}
			records++
			totalBytes += int64(len(line))
			if !locked && plain != nil && totalBytes-syncedBytes >= 1<<20 {
				if e := plain.Sync(); e != nil {
					return e
				}
				syncedBytes = totalBytes
			}
			if !locked && progress != nil && records%128 == 0 {
				progress(records)
			}
		}
		return nil
	}
	limit := reader.size
	mu.Unlock()
	locked = false
	for {
		if err = copyPrefix(limit); err != nil {
			return err
		}
		// Flush the large part outside the append lock. The final sync covers only
		// the bounded tail and directory/manifest commit.
		if plain != nil {
			if err = plain.Sync(); err != nil {
				return err
			}
		} else if err = closeSegment(); err != nil {
			return err
		}
		mu.Lock()
		locked = true
		info, e := os.Stat(path)
		if e != nil {
			return e
		}
		m, e := load(path)
		if e != nil {
			return e
		}
		if !os.SameFile(before, info) || info.Size() < before.Size() || (current == nil) != (m == nil) || m != nil && (m.Generation != current.Generation || m.ActiveStart != current.ActiveStart) {
			return fmt.Errorf("history source changed during cleanup")
		}
		limit = reader.m.ActiveStart + info.Size()
		if limit < readBytes {
			return fmt.Errorf("history source truncated during cleanup")
		}
		if limit-readBytes > 64<<10 {
			mu.Unlock()
			locked = false
			continue
		}
		if err = copyPrefix(limit); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		for _, fence := range fences {
			if fence != nil {
				if err = fence(); err != nil {
					return err
				}
			}
		}
		if !changed {
			return nil
		}
		if plain != nil {
			if err = plain.Sync(); err != nil {
				return err
			}
			if err = plain.Close(); err != nil {
				return err
			}
			if err = os.Rename(plain.Name(), path); err != nil {
				return err
			}
			if err = syncDir(path); err != nil {
				return err
			}
		} else {
			if err = closeSegment(); err != nil {
				return err
			}
			if err = commit(path, &next); err != nil {
				return err
			}
		}
		committed = true
		mu.Unlock()
		locked = false
		if progress != nil {
			progress(records)
		}
		return nil
	}
}
