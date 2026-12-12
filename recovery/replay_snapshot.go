package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type ReplaySnapshot struct {
	Files  int    `json:"files"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// SnapshotReplayDatabase captures stable files while this process owns the
// normal Badger lock. The original owner must first close cleanly. No live-copy
// or lock-bypass option exists. The snapshot is quarantined metadata: validate
// and sanitize its current logical records before export or workload use.
func SnapshotReplayDatabase(ctx context.Context, source, destination string) (result ReplaySnapshot, err error) {
	if _, err = os.Stat(filepath.Join(source, "MANIFEST")); err != nil {
		return result, err
	}
	if _, e := os.Lstat(destination); !os.IsNotExist(e) {
		return result, fmt.Errorf("new snapshot destination required")
	}
	src, err := filepath.Abs(source)
	if err != nil {
		return result, err
	}
	dst, err := filepath.Abs(destination)
	if err != nil {
		return result, err
	}
	for _, path := range []string{src, dst} {
		for current := path; current != filepath.Dir(current); current = filepath.Dir(current) {
			info, e := os.Lstat(current)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return result, e
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return result, fmt.Errorf("symlink snapshot ancestors unsupported")
			}
		}
	}
	for _, pair := range [][2]string{{src, dst}, {dst, src}} {
		rel, e := filepath.Rel(pair[0], pair[1])
		if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return result, fmt.Errorf("snapshot and source must be disjoint")
		}
	}
	lock, err := lockReplayDirectory(source)
	if err != nil {
		return result, err
	}
	defer func() {
		if e := lock.Close(); err == nil {
			err = e
		}
	}()
	if err = os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return result, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(destination), ".replay-snapshot-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tmp)
	entries, err := os.ReadDir(source)
	if err != nil {
		return result, err
	}
	type snapshotEntry struct {
		name   string
		info   os.FileInfo
		size   int64
		digest []byte
	}
	files := make([]snapshotEntry, 0, len(entries))
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		name := entry.Name()
		if name == "LOCK" {
			continue
		}
		if name != "MANIFEST" && name != "KEYREGISTRY" && name != "DISCARD" && !strings.HasSuffix(name, ".sst") && !strings.HasSuffix(name, ".vlog") && !strings.HasSuffix(name, ".mem") {
			return result, fmt.Errorf("unsupported database snapshot file")
		}
		info, e := entry.Info()
		if e != nil {
			return result, e
		}
		if !info.Mode().IsRegular() || entry.Type()&os.ModeSymlink != 0 {
			return result, fmt.Errorf("nonregular snapshot file")
		}
		files = append(files, snapshotEntry{name: name, info: info})
	}
	// Each file retains its own Sync. A small worker pool allows the filesystem
	// to group concurrent flushes instead of paying a serial device round trip
	// for every SST. The owning lock covers all copies and the atomic promotion.
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan int)
	var workers sync.WaitGroup
	var failed sync.Once
	var copyErr error
	for n := 0; n < min(4, len(files)); n++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				file := &files[index]
				size, digest, e := snapshotFile(copyCtx, filepath.Join(source, file.name), filepath.Join(tmp, file.name))
				if e == nil && size != file.info.Size() {
					e = fmt.Errorf("snapshot source changed")
				}
				if e == nil {
					var end os.FileInfo
					end, e = os.Stat(filepath.Join(source, file.name))
					if e == nil && (!end.ModTime().Equal(file.info.ModTime()) || end.Size() != file.info.Size()) {
						e = fmt.Errorf("snapshot source changed")
					}
				}
				if e != nil {
					failed.Do(func() { copyErr = e; cancel() })
					continue
				}
				file.size, file.digest = size, digest
			}
		}()
	}
submit:
	for n := range files {
		select {
		case jobs <- n:
		case <-copyCtx.Done():
			break submit
		}
	}
	close(jobs)
	workers.Wait()
	if copyErr != nil {
		return result, copyErr
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	manifest := sha256.New()
	for _, file := range files {
		fmt.Fprintf(manifest, "%d:%s:%d:%x\n", len(file.name), file.name, file.size, file.digest)
		result.Files++
		result.Bytes += file.size
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if err = syncSnapshotDirectory(tmp); err != nil {
		return result, err
	}
	if err = os.Rename(tmp, destination); err != nil {
		return result, err
	}
	if err = syncSnapshotDirectory(filepath.Dir(destination)); err != nil {
		return result, err
	}
	result.SHA256 = hex.EncodeToString(manifest.Sum(nil))
	return result, nil
}

func snapshotFile(ctx context.Context, source, destination string) (size int64, digest []byte, err error) {
	in, err := os.Open(source)
	if err != nil {
		return 0, nil, err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, nil, err
	}
	h := sha256.New()
	// Keep file-to-file copies eligible for the kernel's copy_file_range path.
	// Bound calls so cancellation is checked between chunks. No hard links are
	// used: Badger truncates obsolete SSTs before unlinking them.
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		var n int64
		n, err = io.CopyN(out, in, 16<<20)
		size += n
		if err == io.EOF {
			err = nil
			break
		}
		if err != nil {
			break
		}
	}
	if err == nil {
		err = out.Sync()
	}
	ce := out.Close()
	if err == nil {
		err = ce
	}
	if err != nil {
		return 0, nil, err
	}
	if _, err = in.Seek(0, io.SeekStart); err != nil {
		return 0, nil, err
	}
	if _, err = io.Copy(h, &contextReader{ctx: ctx, source: in}); err != nil {
		return 0, nil, err
	}
	return size, h.Sum(nil), nil
}

// VerifyReplaySnapshot performs the independent destination reread after the
// original service resumes. A snapshot is not usable until this gate passes.
func VerifyReplaySnapshot(ctx context.Context, path string, expected ReplaySnapshot) error {
	_, e := VerifyReplaySnapshotFingerprint(ctx, path, expected)
	return e
}

func VerifyReplaySnapshotFingerprint(ctx context.Context, path string, expected ReplaySnapshot) (string, error) {
	lock, e := lockReplayDirectory(path)
	if e != nil {
		return "", e
	}
	defer lock.Close()
	entries, e := os.ReadDir(path)
	if e != nil {
		return "", e
	}
	manifest := sha256.New()
	tree := sha256.New()
	var actual ReplaySnapshot
	for _, entry := range entries {
		if e = ctx.Err(); e != nil {
			return "", e
		}
		if entry.Name() == "LOCK" {
			continue
		}
		info, e := entry.Info()
		if e != nil {
			return "", e
		}
		if !info.Mode().IsRegular() || entry.Type()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("nonregular snapshot file")
		}
		f, e := os.Open(filepath.Join(path, entry.Name()))
		if e != nil {
			return "", e
		}
		h := sha256.New()
		size, e := io.Copy(h, &contextReader{ctx: ctx, source: f})
		ce := f.Close()
		if e != nil {
			return "", e
		}
		if ce != nil {
			return "", ce
		}
		fmt.Fprintf(manifest, "%d:%s:%d:%x\n", len(entry.Name()), entry.Name(), size, h.Sum(nil))
		fmt.Fprintf(tree, "%d:%s:%x\n", len(entry.Name()), entry.Name(), h.Sum(nil))
		actual.Files++
		actual.Bytes += size
	}
	actual.SHA256 = hex.EncodeToString(manifest.Sum(nil))
	if actual != expected {
		return "", fmt.Errorf("snapshot file checksum mismatch")
	}
	return hex.EncodeToString(tree.Sum(nil)), nil
}

func syncSnapshotDirectory(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
