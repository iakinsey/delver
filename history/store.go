// Package history provides lossless, record-aligned compressed JSONL segments.
// Logical byte offsets and source identity remain stable across compression.
package history

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Options struct {
	// BeforeCommit is a read-only write fence, checked between chunks and at commit.
	BeforeCommit func() error `json:"-"`
	Enabled      bool         `json:"enabled"`
	SegmentBytes int64        `json:"segment_bytes"`
}

func (o *Options) Resolve() error {
	if o.SegmentBytes == 0 {
		o.SegmentBytes = 8 << 20
	}
	if o.SegmentBytes < 1<<20 || o.SegmentBytes > 64<<20 {
		return fmt.Errorf("history segments must be 1–64 MiB")
	}
	return nil
}

type Segment struct {
	Name  string `json:"name"`
	Start int64  `json:"start"`
	Bytes int64  `json:"bytes"`
}
type manifest struct {
	Version     int       `json:"version"`
	Device      uint64    `json:"device"`
	Inode       uint64    `json:"inode"`
	Generation  uint64    `json:"generation"`
	Segments    []Segment `json:"segments"`
	ActiveStart int64     `json:"active_start"`
	Backup      string    `json:"backup,omitempty"`
	Obsolete    []string  `json:"obsolete,omitempty"`
}

var locks sync.Map
var liveRewrites sync.Map

func rewriting(path string) bool {
	key, _ := filepath.Abs(path)
	_, ok := liveRewrites.Load(key)
	return ok
}

func pathLock(path string) *sync.Mutex {
	key, _ := filepath.Abs(path)
	v, _ := locks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}
func syncDir(path string) error {
	f, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func atomicJSON(path string, v interface{}) error {
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	f, e := os.OpenFile(path+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(raw)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		os.Remove(f.Name())
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	return syncDir(path)
}
func load(path string) (*manifest, error) {
	raw, e := os.ReadFile(path + ".history.json")
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var m manifest
	if e = json.Unmarshal(raw, &m); e != nil {
		return nil, e
	}
	if e = m.validate(); e != nil {
		return nil, e
	}
	return &m, nil
}
func (m *manifest) validate() error {
	if m.Version != 1 || m.ActiveStart < 0 {
		return fmt.Errorf("unsupported history manifest")
	}
	var offset int64
	for _, s := range m.Segments {
		if filepath.Base(s.Name) != s.Name || s.Name == "." || s.Start != offset || s.Bytes <= 0 {
			return fmt.Errorf("invalid history segment")
		}
		offset += s.Bytes
		if offset < 0 {
			return fmt.Errorf("history size overflow")
		}
	}
	if offset != m.ActiveStart {
		return fmt.Errorf("history offsets disagree")
	}
	for _, name := range m.Obsolete {
		if filepath.Base(name) != name || !strings.HasSuffix(name, ".gz") {
			return fmt.Errorf("invalid obsolete history segment")
		}
	}
	if m.Backup != "" && filepath.Base(m.Backup) != m.Backup {
		return fmt.Errorf("invalid history recovery file")
	}
	return nil
}
func fresh(info os.FileInfo) *manifest {
	m := &manifest{Version: 1, Segments: []Segment{}}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		m.Device = uint64(st.Dev)
		m.Inode = st.Ino
	}
	return m
}
func recoverPending(path string) error {
	raw, e := os.ReadFile(path + ".history.pending")
	if os.IsNotExist(e) {
		m, e := load(path)
		if e != nil {
			return e
		}
		if m == nil {
			return nil
		}
		return cleanupCommitted(path, m)
	}
	if e != nil {
		return e
	}
	var m manifest
	if e = json.Unmarshal(raw, &m); e != nil {
		return e
	}
	if e = m.validate(); e != nil {
		return e
	}
	backup := filepath.Join(filepath.Dir(path), m.Backup)
	if m.Backup == "" {
		return fmt.Errorf("history recovery source missing")
	}
	if _, e = os.Stat(backup); os.IsNotExist(e) {
		if e = os.Rename(path, backup); e != nil {
			return e
		}
		if e = syncDir(path); e != nil {
			return e
		}
	} else if e != nil {
		return e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(e) {
		f, e = os.OpenFile(path, os.O_WRONLY, 0600)
	}
	if e != nil {
		return e
	}
	e = f.Sync()
	f.Close()
	if e != nil {
		return e
	}
	if e = os.Rename(path+".history.pending", path+".history.json"); e != nil {
		return e
	}
	if e = syncDir(path); e != nil {
		return e
	}
	return cleanupCommitted(path, &m)
}
func commit(path string, m *manifest) error {
	if e := atomicJSON(path+".history.pending", m); e != nil {
		return e
	}
	return recoverPending(path)
}

type Writer struct {
	path       string
	file       *os.File
	options    Options
	conversion bool
}

func NewWriter(path string, options Options) (*Writer, error) {
	if e := options.Resolve(); e != nil {
		return nil, e
	}
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	if e := recoverPending(path); e != nil {
		return nil, e
	}
	if !rewriting(path) {
		if e := cleanOrphans(path); e != nil {
			return nil, e
		}
	}
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return nil, e
	}
	if info, e := os.Lstat(path); e == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("results destination is not a regular file")
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return nil, e
	}
	if _, e = load(path); e != nil {
		f.Close()
		return nil, e
	}
	_, ce := os.Stat(path + ".history.conversion.json")
	return &Writer{path: path, file: f, options: options, conversion: ce == nil}, nil
}
func (w *Writer) Close() error { return w.file.Close() }
func (w *Writer) Path() string { return w.path }

// Refresh releases a replaced inode even when a paused writer will not append.
func (w *Writer) Refresh() error {
	mu := pathLock(w.path)
	mu.Lock()
	defer mu.Unlock()
	return w.refreshLocked()
}

func (w *Writer) refreshLocked() error {
	current, e := os.Stat(w.path)
	if e != nil {
		return e
	}
	opened, e := w.file.Stat()
	if e != nil {
		return e
	}
	if os.SameFile(current, opened) {
		return nil
	}
	next, e := os.OpenFile(w.path, os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if e = w.file.Close(); e != nil {
		next.Close()
		return e
	}
	w.file = next
	return nil
}

func (w *Writer) Append(raw []byte) error {
	mu := pathLock(w.path)
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(w.path + ".history.pending"); err == nil {
		if err = recoverPending(w.path); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if w.conversion {
		if e := discardConversionLocked(w.path); e != nil {
			return e
		}
		w.conversion = false
	}
	// Another supported writer or a purge may have replaced the active inode.
	if e := w.refreshLocked(); e != nil {
		return e
	}
	if _, e := w.file.Write(raw); e != nil {
		return e
	}
	if e := w.file.Sync(); e != nil {
		return e
	}
	if !w.options.Enabled || rewriting(w.path) {
		return nil
	}
	info, e := w.file.Stat()
	if e != nil {
		return e
	}
	if info.Size() < w.options.SegmentBytes {
		return nil
	}
	if e = w.file.Close(); e != nil {
		return e
	}
	e = convertLocked(context.Background(), w.path, w.options, nil)
	f, openErr := os.OpenFile(w.path, os.O_APPEND|os.O_WRONLY, 0600)
	if openErr == nil {
		w.file = f
	}
	if e != nil {
		return e
	}
	return openErr
}
func (w *Writer) Convert(ctx context.Context, options Options, progress func(int64)) error {
	mu := pathLock(w.path)
	mu.Lock()
	defer mu.Unlock()
	if rewriting(w.path) {
		return fmt.Errorf("history cleanup in progress")
	}
	if e := w.file.Sync(); e != nil {
		return e
	}
	if e := w.file.Close(); e != nil {
		return e
	}
	e := convertLocked(ctx, w.path, options, progress)
	_, conversionErr := os.Stat(w.path + ".history.conversion.json")
	w.conversion = conversionErr == nil
	f, openErr := os.OpenFile(w.path, os.O_APPEND|os.O_WRONLY, 0600)
	if openErr == nil {
		w.file = f
	}
	if e != nil {
		return e
	}
	return openErr
}
func Convert(ctx context.Context, path string, options Options, progress func(int64)) error {
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	return convertLocked(ctx, path, options, progress)
}
func convertLocked(ctx context.Context, path string, options Options, progress func(int64)) (err error) {
	if rewriting(path) {
		return fmt.Errorf("history cleanup in progress")
	}
	if err = options.Resolve(); err != nil {
		return err
	}
	if err = recoverPending(path); err != nil {
		return err
	}
	if err = cleanOrphans(path); err != nil {
		return err
	}
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return nil
	}
	m, err := load(path)
	if err != nil {
		return err
	}
	if m == nil {
		m = fresh(info)
	}

	next := *m
	next.Obsolete = nil
	next.Segments = append([]Segment{}, m.Segments...)
	var copied int64
	checkpoint, e := loadConversion(path)
	if e != nil {
		return e
	}
	identity := fresh(info)
	if checkpoint != nil {
		valid := checkpoint.SourceDevice == identity.Device && checkpoint.SourceInode == identity.Inode && checkpoint.SourceSize == info.Size() && checkpoint.SourceModified == info.ModTime().UnixNano() && checkpoint.OriginalStart == m.ActiveStart && checkpoint.SegmentBytes == options.SegmentBytes
		if valid {
			for name, digest := range checkpoint.Checksums {
				actual, e := checksumFile(filepath.Join(filepath.Dir(path), name))
				if e != nil || actual != digest {
					valid = false
					break
				}
			}
		}
		if !valid {
			if e = discardConversionLocked(path); e != nil {
				return e
			}
			checkpoint = nil
		}
	}
	if checkpoint != nil {
		next = checkpoint.Next
		copied = next.ActiveStart - m.ActiveStart
		if _, e = source.Seek(copied, io.SeekStart); e != nil {
			return e
		}
	}
	if checkpoint == nil {
		checkpoint = &conversionCheckpoint{Version: 1, SourceDevice: identity.Device, SourceInode: identity.Inode, SourceSize: info.Size(), SourceModified: info.ModTime().UnixNano(), OriginalStart: m.ActiveStart, SegmentBytes: options.SegmentBytes, Checksums: map[string]string{}}
	}
	created := []string{}
	committed := false
	defer func() {
		if !committed {
			if _, e := os.Stat(path + ".history.pending"); os.IsNotExist(e) {
				keep := map[string]bool{}
				if c, e := loadConversion(path); e == nil && c != nil {
					for name := range c.Checksums {
						keep[name] = true
					}
				}
				for _, p := range created {
					if !keep[filepath.Base(p)] {
						os.Remove(p)
					}
				}
			}
		}
	}()
	if progress != nil && copied > 0 {
		progress(copied)
	}
	reader := bufio.NewReaderSize(source, 64<<10)
	for copied < info.Size() {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := fmt.Sprintf("%s.segment-%020d-%d.gz", filepath.Base(path), next.ActiveStart, time.Now().UnixNano())
		dest := filepath.Join(filepath.Dir(path), name)
		f, e := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		created = append(created, dest)
		sum := sha256.New()
		z, e := gzip.NewWriterLevel(io.MultiWriter(f, sum), gzip.BestSpeed)
		if e != nil {
			f.Close()
			return e
		}
		var length int64
		fenceFailed := false
		for copied < info.Size() {
			if e = ctx.Err(); e != nil {
				break
			}
			if options.BeforeCommit != nil {
				if e = options.BeforeCommit(); e != nil {
					fenceFailed = true
					break
				}
			}
			part, readErr := reader.ReadSlice('\n')
			if len(part) > 0 {
				_, e = z.Write(part)
				length += int64(len(part))
				copied += int64(len(part))
				if progress != nil {
					progress(copied)
				}
			}
			if e != nil {
				break
			}
			if readErr != nil && readErr != bufio.ErrBufferFull && readErr != io.EOF {
				e = readErr
				break
			}
			if readErr == io.EOF || readErr != bufio.ErrBufferFull && length >= options.SegmentBytes {
				break
			}
		}
		if e == nil {
			e = z.Close()
		} else {
			z.Close()
		}
		if e == nil {
			e = f.Sync()
		}
		ce := f.Close()
		if e == nil {
			e = ce
		}
		if e != nil {
			if fenceFailed && ctx.Err() == nil {
				if cleanup := discardConversionLocked(path); cleanup != nil {
					return cleanup
				}
			}
			return e
		}
		if length == 0 {
			return fmt.Errorf("empty compressed history segment")
		}
		next.Segments = append(next.Segments, Segment{name, next.ActiveStart, length})
		next.ActiveStart += length
		checkpoint.Next = next
		checkpoint.Checksums[name] = fmt.Sprintf("%x", sum.Sum(nil))
		if err = atomicJSON(path+".history.conversion.json", checkpoint); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if options.BeforeCommit != nil {
		if err = options.BeforeCommit(); err != nil {
			if ctx.Err() == nil {
				if e := discardConversionLocked(path); e != nil {
					return e
				}
			}
			return err
		}
	}
	next.Backup = fmt.Sprintf("%s.history-source-%d", filepath.Base(path), time.Now().UnixNano())
	if err = commit(path, &next); err != nil {
		return err
	}
	committed = true
	if e := os.Remove(path + ".history.conversion.json"); e != nil && !os.IsNotExist(e) {
		return e
	}
	return syncDir(path)
}

func cleanupCommitted(path string, m *manifest) error {
	for _, name := range append(append([]string{}, m.Obsolete...), m.Backup) {
		if name == "" {
			continue
		}
		p := filepath.Join(filepath.Dir(path), name)
		if filepath.Base(name) != name || name == filepath.Base(path) {
			return fmt.Errorf("invalid history cleanup path")
		}
		if e := os.Remove(p); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	return syncDir(path)
}

func cleanOrphans(path string) error {
	m, e := load(path)
	if e != nil {
		return e
	}
	keep := map[string]bool{}
	if m != nil {
		for _, s := range m.Segments {
			keep[s.Name] = true
		}
	}
	if c, e := loadConversion(path); e != nil {
		return e
	} else if c != nil {
		for name := range c.Checksums {
			keep[name] = true
		}
	}
	entries, e := os.ReadDir(filepath.Dir(path))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	base := filepath.Base(path)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, base+".history-rewrite-") {
			if info, err := os.Lstat(path); err != nil {
				return err
			} else if !info.Mode().IsRegular() {
				return fmt.Errorf("history rewrite source missing or ambiguous")
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported history rewrite temporary")
			}
			if err = os.Remove(filepath.Join(filepath.Dir(path), name)); err != nil {
				return err
			}
		}
		if !keep[name] && strings.HasSuffix(name, ".gz") && (strings.HasPrefix(name, base+".segment-") || strings.HasPrefix(name, base+".rewrite-")) {
			if e = os.Remove(filepath.Join(filepath.Dir(path), name)); e != nil && !os.IsNotExist(e) {
				return e
			}
		}
	}
	return nil
}
func Recover(path string) error {
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	if e := recoverPending(path); e != nil {
		return e
	}
	return cleanOrphans(path)
}

// ManagedFiles inventories the current immutable segments and active file.
func ManagedFiles(path string) ([]string, error) {
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	m, e := load(path)
	if e != nil {
		return nil, e
	}
	out := []string{path}
	if m != nil {
		out = append(out, path+".history.json")
		for _, s := range m.Segments {
			out = append(out, filepath.Join(filepath.Dir(path), s.Name))
		}
	}
	return out, nil
}
