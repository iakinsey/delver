package originfrontier

// Explicit owning-process preparation for isolated runtime experiments. This
// never starts workers or network listeners and cannot open production paths.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

func BenchmarkPrepareCapturedColdSnapshots(b *testing.B) {
	if b.N != 1 {
		b.Fatal("preparation requires -benchtime=1x")
	}
	layoutPath, policyPath := os.Getenv("DELVER_NATIVE_HISTORY_LAYOUT"), os.Getenv("DELVER_NATIVE_HISTORY_POLICY")
	mode := os.Getenv("DELVER_NATIVE_COLD_PREPARE")
	if (mode != "isolated" && mode != "isolated-reuse") || layoutPath == "" || policyPath == "" {
		b.Fatal("explicit isolated preparation, layout and policy required")
	}
	layout, err := ReadLayout(layoutPath)
	if err != nil {
		b.Fatal(err)
	}
	for _, shard := range layout.Shards {
		resolved, err := filepath.EvalSymlinks(shard.Path)
		if err != nil || resolved != shard.Path || !isolatedCapturedShardPath(resolved) {
			b.Fatal("preparation accepts closed isolated shards only", err)
		}
	}
	policy, err := protection.Open(policyPath)
	if err != nil {
		b.Fatal(err)
	}
	defer policy.Close()
	for node, shard := range layout.Shards {
		started := time.Now()
		s, err := OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/len(layout.Shards), policy)
		if err != nil {
			b.Fatal(err)
		}
		if s.cold != nil && !s.cold.disabled.Load() {
			if err = certifyCapturedColdCoverage(s); err != nil {
				s.Close()
				b.Fatal(err)
			}
			if err = s.Close(); err != nil {
				b.Fatal(err)
			}
			b.Logf("shard=%d reused_valid_snapshot=true", node)
			continue
		}
		if mode == "isolated-reuse" {
			s.Close()
			b.Fatal("reuse-only screen requires existing valid snapshots; no rebuild attempted", node)
		}
		// An interrupted or invalidated derived copy may be replaced only
		// under its database owner; primary URL state is never removed.
		if err = s.dropColdSnapshot(); err != nil {
			s.Close()
			b.Fatal(err)
		}
		rows, excluded, e := prepareCapturedColdSnapshot(s, shard.Path, func(host string) bool { return layout.Owner(site.Key(host)) == node })
		closeErr := s.Close()
		if e != nil || closeErr != nil {
			b.Fatal(errors.Join(e, closeErr))
		}
		// The ordinary reader verifies the seal, owner and checksum. No special
		// benchmark reader is allowed to stand in for runtime activation.
		s, err = OpenSpineStore(shard.Path, shard.Token, layout.Buckets(node), layout.CacheMiB/len(layout.Shards), policy)
		if err != nil {
			b.Fatal(err)
		}
		loaded := s.cold != nil && !s.cold.disabled.Load()
		err = s.Close()
		if err != nil || !loaded {
			b.Fatal("prepared runtime snapshot did not load", err)
		}
		b.Logf("shard=%d retained=%d excluded=%d elapsed=%s runtime_loaded=true", node, rows, excluded, time.Since(started))
	}
}

func prepareCapturedColdSnapshot(s *SpineStore, path string, owns func(string) bool) (uint64, uint64, error) {
	if coldSnapshotRoot(path) != s.coldRoot {
		return 0, 0, errors.New("preparation path differs from the owned shard")
	}
	return s.buildReceiptCache(context.Background(), owns, nil)
}

// Explicit one-time upgrade of old experiment artifacts. Full-file hashing is
// allowed here, never on ordinary application startup or discovery lookup.
func certifyCapturedColdCoverage(s *SpineStore) error {
	c := s.cold
	if c.meta.Complete {
		return nil
	}
	st, err := c.reader.file.Stat()
	if err != nil {
		return err
	}
	if st.Size()-c.reader.data != int64(c.meta.Records)*coldDirectoryRecord {
		return nil
	}
	h := sha256.New()
	if _, err = io.Copy(h, io.NewSectionReader(c.reader.file, 0, st.Size())); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != c.meta.DataSHA256 {
		return errors.New("old cold snapshot build checksum mismatch")
	}
	view, err := s.acquireView()
	if err != nil {
		return err
	}
	defer view.reader.release()
	meta := c.meta
	meta.Complete = true
	meta.Epoch = s.coldEpoch
	meta.Revision = view.coldRevision
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(c.root, ".coverage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(c.root, "meta.json")); err != nil {
		return err
	}
	dir, err := os.Open(c.root)
	if err != nil {
		return err
	}
	err = errors.Join(dir.Sync(), dir.Close())
	if err != nil {
		return err
	}
	return s.sealColdSnapshot(context.Background(), meta)
}
