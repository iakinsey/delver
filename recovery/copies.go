// Package recovery sanitizes explicitly selected offline project recovery copies.
// It never opens a live database by bypassing its lock.
package recovery

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type Result struct {
	protection.RecoveryProof
	Path   string `json:"path"`
	Format string `json:"format"`
	Files  int64  `json:"files"`
	Error  string `json:"error,omitempty"`
}

func Fingerprint(path string) (string, error) { return FingerprintContext(context.Background(), path) }
func FingerprintContext(ctx context.Context, path string) (string, error) {
	if e := ctx.Err(); e != nil {
		return "", e
	}
	info, e := os.Lstat(path)
	if e != nil {
		return "", e
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("symlink recovery copies are unsupported")
	}
	h := sha256.New()
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("regular file or directory recovery copy required")
		}
		f, e := os.Open(path)
		if e != nil {
			return "", e
		}
		defer f.Close()
		_, e = io.Copy(h, &contextReader{ctx: ctx, source: f})
		return fmt.Sprintf("%x", h.Sum(nil)), e
	}
	files := []string{}
	e = filepath.WalkDir(path, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in recovery copy")
		}
		if !d.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	if e != nil {
		return "", e
	}
	sort.Strings(files)
	for _, p := range files {
		relative, _ := filepath.Rel(path, p)
		digest, e := FingerprintContext(ctx, p)
		if e != nil {
			return "", e
		}
		fmt.Fprintf(h, "%d:%s:%s\n", len(relative), relative, digest)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
func copyFileContext(ctx context.Context, source, destination string) error {
	in, e := os.Open(source)
	if e != nil {
		return e
	}
	defer in.Close()
	out, e := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = io.Copy(out, &contextReader{ctx: ctx, source: in})
	if e == nil {
		e = out.Sync()
	}
	ce := out.Close()
	if e == nil {
		e = ce
	}
	return e
}
func syncParent(path string) error {
	f, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func sanitizeReport(ctx context.Context, path string, policy protection.RecoveryPolicy) error {
	m := protection.NewMatcher(policy.Entries, policy.Targets)
	s, e := report.Open(path, false)
	if e != nil {
		return e
	}
	defer s.Close()
	if e = s.PurgeMatchingHosts(ctx, m.MatchesDomain); e != nil {
		return e
	}
	for _, entry := range policy.Entries {
		if !entry.Domain {
			if e = s.PurgeURL(ctx, entry.Value); e != nil {
				return e
			}
		}
	}
	return s.VerifyPurged(ctx, policy.Entries, policy.Targets)
}
func sanitizeFrontier(ctx context.Context, path string, policy protection.RecoveryPolicy, params *frontier.StoreParams) error {
	if params == nil {
		return fmt.Errorf("frontier recovery requires its retained StoreParams; no defaults are inferred")
	}
	p := *params
	p.Path = path
	s, e := frontier.OpenStore(p)
	if e != nil {
		return e
	}
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	if e = s.PurgeMatching(ctx, match); e != nil {
		s.Close()
		return e
	}
	if e = s.VerifyNoMatches(ctx, match); e != nil {
		s.Close()
		return e
	}
	compact := path + ".clean-state"
	_, _, e = s.CompactCopy(ctx, compact)
	ce := s.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e = os.RemoveAll(path); e != nil {
		return e
	}
	return os.Rename(compact, path)
}
func sanitizeJSON(path string, match func(string) bool) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, (128<<20)+1))
	if e != nil {
		return e
	}
	if len(raw) > 128<<20 {
		return fmt.Errorf("metadata JSON exceeds inspection bound")
	}
	clean, changed, e := protection.SanitizeJSON(raw, match)
	if e != nil {
		return e
	}
	if !changed {
		return nil
	}
	if clean == nil {
		clean = []byte("null\n")
	}
	return os.WriteFile(path, clean, 0600)
}
func unpack(ctx context.Context, source, destination string) (bool, error) {
	f, e := os.Open(source)
	if e != nil {
		return false, e
	}
	defer f.Close()
	b := bufio.NewReader(f)
	magic, e := b.Peek(2)
	if e != nil {
		return false, e
	}
	var reader io.Reader = b
	compressed := magic[0] == 31 && magic[1] == 139
	if compressed {
		z, e := gzip.NewReader(b)
		if e != nil {
			return false, e
		}
		defer z.Close()
		reader = z
	}
	t := tar.NewReader(&contextReader{ctx: ctx, source: reader})
	var total int64
	for {
		head, e := t.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return false, e
		}
		name := filepath.Clean(head.Name)
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return false, fmt.Errorf("unsafe archive path")
		}
		path := filepath.Join(destination, name)
		switch head.Typeflag {
		case tar.TypeDir:
			if e = os.MkdirAll(path, 0700); e != nil {
				return false, e
			}
		case tar.TypeReg:
			total += head.Size
			if head.Size < 0 || total > 64<<30 {
				return false, fmt.Errorf("archive exceeds 64 GiB extraction bound")
			}
			if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
				return false, e
			}
			out, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if e != nil {
				return false, e
			}
			_, e = io.Copy(out, t)
			ce := out.Close()
			if e == nil {
				e = ce
			}
			if e != nil {
				return false, e
			}
		default:
			return false, fmt.Errorf("archive links and special files are unsupported")
		}
	}
	return compressed, nil
}
func pack(ctx context.Context, source, destination string, compressed bool) error {
	out, e := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer out.Close()
	var w io.Writer = out
	var z *gzip.Writer
	if compressed {
		z, e = gzip.NewWriterLevel(out, gzip.BestSpeed)
		if e != nil {
			return e
		}
		w = z
	}
	t := tar.NewWriter(w)
	e = filepath.WalkDir(source, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if p == source {
			return nil
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		head, e := tar.FileInfoHeader(info, "")
		if e != nil {
			return e
		}
		head.Name, e = filepath.Rel(source, p)
		if e != nil {
			return e
		}
		if e = t.WriteHeader(head); e != nil {
			return e
		}
		if !d.IsDir() {
			f, e := os.Open(p)
			if e != nil {
				return e
			}
			_, e = io.Copy(t, &contextReader{ctx: ctx, source: f})
			ce := f.Close()
			if e == nil {
				e = ce
			}
			return e
		}
		return nil
	})
	if e != nil {
		return e
	}
	if e = t.Close(); e != nil {
		return e
	}
	if z != nil {
		if e = z.Close(); e != nil {
			return e
		}
	}
	return out.Sync()
}
func sanitizeTree(ctx context.Context, root string, policy protection.RecoveryPolicy, params *frontier.StoreParams) (int64, error) {
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	var count int64
	knownHistory := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if path == root {
			return nil
		}
		if _, e := os.Lstat(path); os.IsNotExist(e) {
			return nil
		}
		if knownHistory[path] {
			return nil
		}
		if d.IsDir() {
			if _, e = os.Stat(filepath.Join(path, "MANIFEST")); e == nil {
				if filepath.Base(path) != "frontier" {
					return fmt.Errorf("unknown database in archive")
				}
				if e = sanitizeFrontier(ctx, path, policy, params); e != nil {
					return e
				}
				count++
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		switch {
		case strings.Contains(name, ".atlas.sqlite"):
			return os.Remove(path)
		case name == "protection.sqlite":
			e = inspectTextSQLite(ctx, path, nil)
		case strings.HasSuffix(name, ".sqlite-shm"):
			e = os.Remove(path)
		case strings.HasSuffix(name, ".sqlite-wal"):
			info, statErr := os.Stat(path)
			if statErr != nil {
				return statErr
			}
			if info.Size() != 0 {
				return fmt.Errorf("nonempty detached SQLite WAL requires its database")
			}
			e = os.Remove(path)
		case strings.HasSuffix(name, ".sqlite"):
			e = sanitizeReport(ctx, path, policy)
		case strings.HasSuffix(name, ".jsonl"):
			e = protection.RewriteJSONL(ctx, path, match)
			if e == nil && history.Segmented(path) {
				files, err := history.ManagedFiles(path)
				if err != nil {
					return err
				}
				for _, file := range files {
					if file != path {
						knownHistory[file] = true
					}
				}
			}
		case strings.HasSuffix(name, ".json"):
			e = sanitizeJSON(path, match)
		default:
			return fmt.Errorf("unsupported recovery file %s", name)
		}
		if e == nil {
			count++
		}
		return e
	})
	return count, err
}

// Sanitize creates a verified replacement before atomically exchanging the
// selected offline copy. An interruption retains a journal and never yields a
// successful proof until obsolete source copies have been removed.
func Sanitize(ctx context.Context, path, format string, policy protection.RecoveryPolicy, params *frontier.StoreParams) (result Result, err error) {
	result.Path = path
	result.Format = format
	result.Policy = policy.Digest
	result.Unknown = 1
	defer func() {
		if err != nil {
			result.Error = err.Error()
		}
	}()
	if err = policy.Validate(); err != nil {
		return result, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) == string(filepath.Separator) {
		return result, fmt.Errorf("absolute recovery copy path required")
	}
	if recovered, e := recoverCopy(ctx, path, format, policy, params); e != nil {
		return result, e
	} else if recovered != nil {
		return *recovered, nil
	}
	result.Before, err = FingerprintContext(ctx, path)
	if err != nil {
		return result, err
	}
	parent := filepath.Dir(path)
	scratch, err := os.MkdirTemp(parent, ".delver-recovery-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(scratch)
	next := filepath.Join(scratch, "replacement")
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	switch format {
	case "frontier":
		if err = copyTree(ctx, path, next); err != nil {
			return result, err
		}
		err = sanitizeFrontier(ctx, next, policy, params)
		result.Files = 1
	case "jsonl", "report-sqlite":
		if err = copyFileContext(ctx, path, next); err != nil {
			return result, err
		}
		if format == "jsonl" {
			if _, e := os.Stat(path + ".history.json"); e == nil {
				return result, fmt.Errorf("register segmented history as a complete archive")
			}
			err = protection.RewriteJSONL(ctx, next, match)
		} else {
			err = sanitizeReport(ctx, next, policy)
		}
		result.Files = 1
	case "sqlite-gzip":
		var in *os.File
		in, err = os.Open(path)
		if err != nil {
			return result, err
		}
		z, e := gzip.NewReader(in)
		if e != nil {
			in.Close()
			return result, e
		}
		dbPath := filepath.Join(scratch, "report.sqlite")
		out, e := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			z.Close()
			in.Close()
			return result, e
		}
		_, err = io.Copy(out, &contextReader{ctx: ctx, source: io.LimitReader(z, (64<<30)+1)})
		if err == nil {
			if info, e := out.Stat(); e != nil {
				err = e
			} else if info.Size() > 64<<30 {
				err = fmt.Errorf("recovery database exceeds 64 GiB bound")
			}
		}
		out.Close()
		z.Close()
		in.Close()
		if err == nil {
			err = sanitizeReport(ctx, dbPath, policy)
		}
		if err != nil {
			return result, err
		}
		out, err = os.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return result, err
		}
		compressed, _ := gzip.NewWriterLevel(out, gzip.BestSpeed)
		db, e := os.Open(dbPath)
		if e != nil {
			out.Close()
			return result, e
		}
		_, err = io.Copy(compressed, db)
		db.Close()
		if err == nil {
			err = compressed.Close()
		}
		if err == nil {
			err = out.Sync()
		}
		out.Close()
		result.Files = 1
	case "directory":
		if err = copyTree(ctx, path, next); err != nil {
			return result, err
		}
		result.Files, err = sanitizeTree(ctx, next, policy, params)
	case "tar":
		root := filepath.Join(scratch, "tree")
		if err = os.Mkdir(root, 0700); err != nil {
			return result, err
		}
		compressed, e := unpack(ctx, path, root)
		if e != nil {
			return result, e
		}
		result.Files, err = sanitizeTree(ctx, root, policy, params)
		if err == nil {
			err = pack(ctx, root, next, compressed)
		}
	default:
		return result, fmt.Errorf("unsupported recovery format; verification remains pending")
	}
	if err != nil {
		return result, err
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	result.After, err = FingerprintContext(ctx, next)
	if err != nil {
		return result, err
	}
	return replacePreparedCopy(ctx, path, next, "protection", result)
}

func copyTree(ctx context.Context, source, destination string) error {
	return filepath.WalkDir(source, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in recovery copy")
		}
		relative, e := filepath.Rel(source, path)
		if e != nil {
			return e
		}
		target := filepath.Join(destination, relative)
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		return copyFileContext(ctx, path, target)
	})
}

// Long offline copies remain cancellable between reads.
type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.source.Read(p)
}
