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

const MaxRecordBytes = 128 << 20

func ReadLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, e := r.ReadSlice('\n')
		if len(line)+len(part) > MaxRecordBytes {
			return nil, fmt.Errorf("history record exceeds 128 MiB rewrite bound")
		}
		line = append(line, part...)
		if e != bufio.ErrBufferFull {
			return line, e
		}
	}
}

// Rewrite streams into compressed replacement segments. A failed rewrite leaves
// the original dataset intact; a durable pending manifest is recoverable.
func Rewrite(ctx context.Context, path string, transform func([]byte) ([]byte, bool, error), fences ...func() error) (err error) {
	if err = DiscardConversion(path); err != nil {
		return err
	}
	reader, err := Open(path)
	if err != nil {
		return err
	}
	defer reader.Close()
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	if rewriting(path) {
		return fmt.Errorf("history cleanup in progress")
	}
	current, err := load(path)
	if err != nil {
		return err
	}
	if current == nil {
		return rewritePlain(ctx, path, reader, transform, fences...)
	}
	if current.ActiveStart != reader.m.ActiveStart || current.Generation != reader.m.Generation {
		return fmt.Errorf("history changed; retry rewrite")
	}
	next := *current
	next.Segments = []Segment{}
	next.ActiveStart = 0
	next.Generation++
	next.Obsolete = nil
	for _, s := range current.Segments {
		next.Obsolete = append(next.Obsolete, s.Name)
	}
	next.Backup = fmt.Sprintf("%s.history-source-%d", filepath.Base(path), time.Now().UnixNano())
	var out *os.File
	var z *gzip.Writer
	var count int64
	var name string
	created := []string{}
	changed := false
	committed := false
	defer func() {
		if z != nil {
			z.Close()
		}
		if out != nil {
			out.Close()
		}
		if !committed {
			if _, e := os.Stat(path + ".history.pending"); os.IsNotExist(e) {
				for _, p := range created {
					os.Remove(p)
				}
			}
		}
	}()
	closeSegment := func() error {
		if z == nil {
			return nil
		}
		if e := z.Close(); e != nil {
			return e
		}
		z = nil
		if e := out.Sync(); e != nil {
			return e
		}
		if e := out.Close(); e != nil {
			return e
		}
		out = nil
		next.Segments = append(next.Segments, Segment{name, next.ActiveStart, count})
		next.ActiveStart += count
		count = 0
		return nil
	}
	b := bufio.NewReaderSize(reader, 64<<10)
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		line, readErr := ReadLine(b)
		if len(bytes.TrimSpace(line)) > 0 {
			clean, diff, e := transform(line)
			if e != nil {
				return e
			}
			changed = changed || diff
			if len(clean) > 0 {
				if z == nil {
					name = fmt.Sprintf("%s.rewrite-%d-%020d.gz", filepath.Base(path), time.Now().UnixNano(), next.ActiveStart)
					dest := filepath.Join(filepath.Dir(path), name)
					out, e = os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
					if e != nil {
						return e
					}
					created = append(created, dest)
					z, e = gzip.NewWriterLevel(out, gzip.BestSpeed)
					if e != nil {
						return e
					}
				}
				if _, err = z.Write(clean); err != nil {
					return err
				}
				count += int64(len(clean))
				if count >= 8<<20 {
					if err = closeSegment(); err != nil {
						return err
					}
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if err = closeSegment(); err != nil {
		return err
	}
	if !changed {
		return nil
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
	if err = commit(path, &next); err != nil {
		return err
	}
	committed = true
	return nil
}
func Segmented(path string) bool { _, e := os.Stat(path + ".history.json"); return e == nil }
