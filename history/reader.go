package history

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

type logicalInfo struct {
	os.FileInfo
	size          int64
	device, inode uint64
}

func (s logicalInfo) Size() int64 { return s.size }
func (s logicalInfo) Sys() interface{} {
	if old, ok := s.FileInfo.Sys().(*syscall.Stat_t); ok {
		v := *old
		v.Dev = s.device
		v.Ino = s.inode
		return &v
	}
	return s.FileInfo.Sys()
}

type gzipFile struct {
	*gzip.Reader
	file *os.File
}

func (g *gzipFile) Close() error {
	e := g.Reader.Close()
	ce := g.file.Close()
	if e != nil {
		return e
	}
	return ce
}

type Reader struct {
	mu             sync.Mutex
	path           string
	m              *manifest
	info           os.FileInfo
	active         *os.File
	source         io.ReadCloser
	index          int
	position, size int64
}

func Open(path string) (*Reader, error) {
	mu := pathLock(path)
	mu.Lock()
	defer mu.Unlock()
	return openLocked(path)
}

func openLocked(path string) (*Reader, error) {
	if _, e := os.Stat(path + ".history.pending"); e == nil {
		return nil, fmt.Errorf("history transition pending; retry after recovery")
	}
	if info, e := os.Lstat(path); e == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("history source is not a regular file")
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	info, e := f.Stat()
	if e != nil {
		f.Close()
		return nil, e
	}
	m, e := load(path)
	if e != nil {
		f.Close()
		return nil, e
	}
	if m == nil {
		m = fresh(info)
	}
	return &Reader{path: path, m: m, active: f, info: info, index: -2, size: m.ActiveStart + info.Size()}, nil
}
func (r *Reader) Stat() (os.FileInfo, error) {
	return logicalInfo{r.info, r.size, r.m.Device, r.m.Inode + r.m.Generation}, nil
}
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.source != nil {
		r.source.Close()
		r.source = nil
	}
	return r.active.Close()
}
func (r *Reader) Seek(offset int64, whence int) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seek(offset, whence)
}
func (r *Reader) seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.position
	case io.SeekEnd:
		offset += r.size
	default:
		return 0, fmt.Errorf("invalid history seek")
	}
	if offset < 0 {
		return 0, fmt.Errorf("negative history seek")
	}
	if r.source != nil {
		r.source.Close()
		r.source = nil
	}
	r.index = -2
	r.position = offset
	return offset, nil
}
func (r *Reader) Read(p []byte) (int, error) { r.mu.Lock(); defer r.mu.Unlock(); return r.read(p) }
func (r *Reader) read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.position >= r.size {
		return 0, io.EOF
	}
	index := -1
	var start, length int64
	ranges := r.m.Segments
	// Segment offsets are sorted. Binary search avoids work proportional to the
	// entire archive on each decompressed read.
	lo, hi := 0, len(ranges)
	for lo < hi {
		mid := (lo + hi) / 2
		if ranges[mid].Start+ranges[mid].Bytes <= r.position {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(ranges) {
		index = lo
		start = ranges[lo].Start
		length = ranges[lo].Bytes
	} else {
		start = r.m.ActiveStart
		length = r.size - start
	}
	if r.index != index {
		if r.source != nil {
			r.source.Close()
			r.source = nil
		}
		if index >= 0 {
			f, e := os.Open(filepath.Join(filepath.Dir(r.path), ranges[index].Name))
			if e != nil {
				return 0, e
			}
			z, e := gzip.NewReader(f)
			if e != nil {
				f.Close()
				return 0, e
			}
			g := &gzipFile{z, f}
			if _, e = io.CopyN(io.Discard, g, r.position-start); e != nil {
				g.Close()
				return 0, e
			}
			r.source = g
		} else {
			if _, e := r.active.Seek(r.position-start, io.SeekStart); e != nil {
				return 0, e
			}
		}
		r.index = index
	}
	remaining := start + length - r.position
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	var n int
	var e error
	if index >= 0 {
		n, e = r.source.Read(p)
	} else {
		n, e = r.active.Read(p)
	}
	r.position += int64(n)
	if e == io.EOF && r.position < start+length {
		return n, io.ErrUnexpectedEOF
	}
	if r.position == start+length && index >= 0 {
		var check [1]byte
		extra, checkErr := r.source.Read(check[:])
		if extra != 0 {
			return n, fmt.Errorf("compressed history length mismatch")
		}
		if checkErr != io.EOF {
			if checkErr == nil {
				checkErr = io.ErrNoProgress
			}
			return n, checkErr
		}
		r.source.Close()
		r.source = nil
		r.index = -2
		e = nil
	}
	if n == 0 && e == nil {
		return 0, io.ErrNoProgress
	}
	if n > 0 && e == io.EOF {
		e = nil
	}
	return n, e
}

// Size returns logical bytes including compressed segments.
func Size(path string) (int64, error) {
	r, e := Open(path)
	if e != nil {
		return 0, e
	}
	defer r.Close()
	return r.size, nil
}

type unlockedReader struct{ r *Reader }

func (u unlockedReader) Read(p []byte) (int, error) { return u.r.read(p) }
func (r *Reader) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.position
	if _, e := r.seek(off, io.SeekStart); e != nil {
		return 0, e
	}
	defer r.seek(old, io.SeekStart)
	n, e := io.ReadFull(unlockedReader{r}, p)
	if e == io.ErrUnexpectedEOF {
		e = io.EOF
	}
	return n, e
}
