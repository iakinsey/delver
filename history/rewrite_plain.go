package history

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Called under the existing per-path lock. Plain histories remain plain;
// replacement gives importers a new inode and therefore a new source generation.
func rewritePlain(ctx context.Context, path string, reader *Reader, transform func([]byte) ([]byte, bool, error), fences ...func() error) error {
	before, e := os.Stat(path)
	if e != nil {
		return e
	}
	temp, e := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".history-rewrite-")
	if e != nil {
		return e
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	b := bufio.NewReaderSize(reader, 64<<10)
	out := bufio.NewWriterSize(temp, 64<<10)
	changed := false
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		line, readErr := ReadLine(b)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if len(bytes.TrimSpace(line)) > 0 {
			clean, diff, err := transform(line)
			if err != nil {
				return err
			}
			changed = changed || diff
			if _, e = out.Write(clean); e != nil {
				return e
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if !changed {
		return nil
	}
	if e = out.Flush(); e != nil {
		return e
	}
	if e = temp.Sync(); e != nil {
		return e
	}
	if e = temp.Close(); e != nil {
		return e
	}
	current, e := os.Stat(path)
	if e != nil {
		return e
	}
	if !os.SameFile(before, current) || before.Size() != current.Size() || before.ModTime() != current.ModTime() {
		return fmt.Errorf("plain history changed during rewrite")
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	for _, fence := range fences {
		if fence != nil {
			if e = fence(); e != nil {
				return e
			}
		}
	}
	if e = os.Rename(temp.Name(), path); e != nil {
		return e
	}
	return syncDir(filepath.Dir(path))
}
