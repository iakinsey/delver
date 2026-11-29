package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/resource/badgerstore"
)

type contentCompaction struct {
	Version     int    `json:"version"`
	Source      string `json:"source"`
	Replacement string `json:"replacement"`
	Obsolete    string `json:"obsolete"`
	Phase       string `json:"phase"`
	Digest      string `json:"digest,omitempty"`
}

func compactionJournal(path string) string { return path + ".text-compaction.json" }
func writeContentCompaction(j contentCompaction) error {
	raw, e := json.Marshal(j)
	if e != nil {
		return e
	}
	return protection.ReplaceFile(context.Background(), compactionJournal(j.Source), raw)
}
func contentDatabaseDigest(path string, options badger.Options) (string, error) {
	if info, e := os.Lstat(filepath.Join(path, "MANIFEST")); e != nil {
		return "", e
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("request-queue manifest missing or ambiguous")
	}
	db, e := badger.Open(options.WithDir(path).WithValueDir(path))
	if e != nil {
		return "", e
	}
	digest, e := badgerstore.Digest(context.Background(), db)
	ce := db.Close()
	if e != nil {
		return "", e
	}
	return digest, ce
}
func recoverContentCompaction(path string, options badger.Options) error {
	absolute, e := filepath.Abs(path)
	if e != nil {
		return e
	}
	path = absolute
	raw, e := os.ReadFile(compactionJournal(path))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	var j contentCompaction
	if e = json.Unmarshal(raw, &j); e != nil {
		return e
	}
	parent := filepath.Dir(path)
	prefix := filepath.Base(path) + ".text-clean-"
	if j.Version != 1 || j.Source != path || filepath.Dir(j.Replacement) != parent || !strings.HasPrefix(filepath.Base(j.Replacement), prefix) || j.Obsolete != j.Replacement+".obsolete" {
		return fmt.Errorf("invalid request-queue content compaction journal")
	}
	exists := func(path string) (bool, error) {
		info, e := os.Lstat(path)
		if os.IsNotExist(e) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("ambiguous request-queue compaction path")
		}
		return true, nil
	}
	source, e := exists(path)
	if e != nil {
		return e
	}
	next, e := exists(j.Replacement)
	if e != nil {
		return e
	}
	old, e := exists(j.Obsolete)
	if e != nil {
		return e
	}
	if j.Phase == "building" {
		if !source || old {
			return fmt.Errorf("inconsistent interrupted request-queue copy")
		}
		if next {
			if e = os.RemoveAll(j.Replacement); e != nil {
				return e
			}
		}
		if e = os.Remove(compactionJournal(path)); e != nil {
			return e
		}
		return protection.SyncDirectory(parent)
	}
	if j.Phase != "ready" || j.Digest == "" {
		return fmt.Errorf("unsupported request-queue compaction phase")
	}
	verify := func(path string) error {
		actual, e := contentDatabaseDigest(path, options)
		if e != nil {
			return e
		}
		if actual != j.Digest {
			return fmt.Errorf("request-queue compaction state mismatch")
		}
		return nil
	}
	if source && next && !old {
		actual, e := contentDatabaseDigest(path, options)
		if e != nil {
			return e
		}
		if actual != j.Digest {
			// The authoritative source advanced before replacement. Preserve it and
			// abandon only the verified candidate; the failed maintenance stays failed.
			if e = os.RemoveAll(j.Replacement); e != nil {
				return e
			}
			if e = os.Remove(compactionJournal(path)); e != nil {
				return e
			}
			return protection.SyncDirectory(parent)
		}
		if e = verify(j.Replacement); e != nil {
			return e
		}
		if e = os.Rename(path, j.Obsolete); e != nil {
			return e
		}
		if e = protection.SyncDirectory(parent); e != nil {
			return e
		}
		source = false
		old = true
	}
	if !source && next && old {
		if e = verify(j.Replacement); e != nil {
			return e
		}
		if e = os.Rename(j.Replacement, path); e != nil {
			return e
		}
		if e = protection.SyncDirectory(parent); e != nil {
			return e
		}
		source = true
		next = false
	}
	if source && !next {
		if e = verify(path); e != nil {
			return e
		}
		if old {
			if e = verify(j.Obsolete); e != nil {
				return e
			}
			if e = os.RemoveAll(j.Obsolete); e != nil {
				return e
			}
		}
		if e = os.Remove(compactionJournal(path)); e != nil {
			return e
		}
		return protection.SyncDirectory(parent)
	}
	return fmt.Errorf("ambiguous interrupted request-queue compaction")
}

// CompactStoredContent removes superseded physical copies only after the latest
// queue state has been copied and compared exactly. It retains all retry/lease,
// output-receipt and counter keys. Recovery completes before reopening the queue.
func (s *crawlQueue) CompactStoredContent(ctx context.Context) error {
	return s.policy.GuardMany(nil, func() error {
		s.dbMu.Lock()
		defer s.dbMu.Unlock()
		if s.closed {
			return badger.ErrDBClosed
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		options := s.db.Opts()
		source, e := filepath.Abs(s.params.Path)
		if e != nil {
			return e
		}
		target, e := os.MkdirTemp(filepath.Dir(source), filepath.Base(source)+".text-clean-")
		if e != nil {
			return e
		}
		j := contentCompaction{Version: 1, Source: source, Replacement: target, Obsolete: target + ".obsolete", Phase: "building"}
		if e = writeContentCompaction(j); e != nil {
			os.RemoveAll(target)
			return e
		}
		digest, after, e := badgerstore.CompactCopy(ctx, s.db, target)
		if e != nil {
			os.RemoveAll(target)
			os.Remove(compactionJournal(source))
			protection.SyncDirectory(filepath.Dir(source))
			return e
		}
		if digest != after {
			return fmt.Errorf("request-queue compacted state differs")
		}
		if e = ctx.Err(); e != nil {
			os.RemoveAll(target)
			os.Remove(compactionJournal(source))
			return e
		}
		j.Phase = "ready"
		j.Digest = digest
		if e = writeContentCompaction(j); e != nil {
			return e
		}
		if e = s.db.Close(); e != nil {
			s.closed = true
			return e
		}
		s.closed = true
		// Once replacement begins, finish the verified directory transition even if
		// cancellation arrived; no changed logical state or obsolete copy is exposed.
		transitionErr := recoverContentCompaction(source, options)
		reopened, openErr := badger.Open(options)
		if openErr == nil {
			s.db = reopened
			s.closed = false
		}
		if transitionErr != nil {
			return transitionErr
		}
		return openErr
	})
}
