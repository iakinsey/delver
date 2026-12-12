package originfrontier

// Initial cache construction belongs to explicit, owner-controlled migration,
// never an ordinary refill or application startup. The primary shard remains
// authoritative and a changed source cannot publish its derived cache seal.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

// PrepareReceiptCache uses the existing paused migration operation. Each
// shard is independently owned; cancellation leaves its primary records intact.
// Restarting migration reuses valid caches and replaces only owned invalid ones.
func (q *PagedQueue) PrepareReceiptCache(ctx context.Context, progress func(int, uint64) error) error {
	if q.options.Policy == nil || q.options.Layout == nil || !q.nativeURLAccounting.Load() {
		return errors.New("receipt preparation requires protected native accounting")
	}
	for node, backend := range q.backends {
		if err := ctx.Err(); err != nil {
			return err
		}
		owned, ok := backend.(*SpinePageBackend)
		if !ok {
			return errors.New("receipt preparation requires native shard ownership")
		}
		s := owned.Store
		if s.cold != nil && !s.cold.disabled.Load() && s.cold.meta.Policy == q.options.Policy.DestinationDigest() {
			continue
		}
		if err := s.dropColdSnapshot(); err != nil {
			return err
		}
		_, _, err := s.buildReceiptCache(ctx, func(host string) bool { return q.ownerIndex(site.Key(host)) == node }, func(scanned uint64) error {
			if progress != nil {
				return progress(node, scanned)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *SpineStore) buildReceiptCache(ctx context.Context, owns func(string) bool, progress func(uint64) error) (rows, excluded uint64, err error) {
	if err = ctx.Err(); err != nil {
		return 0, 0, err
	}
	fence := s.policy.WriteFence()
	policy := s.policy.RecoveryPolicy()
	selector, err := newNativeAccountingSelector(policy.Entries, policy.Targets)
	if err != nil {
		return 0, 0, err
	}
	view, err := s.acquireView()
	if err != nil {
		return 0, 0, err
	}
	defer view.reader.release()
	raw, closer, err := view.reader.snapshot.Get(nativeURLTotalsKey)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return 0, 0, err
	}
	if errors.Is(err, pebble.ErrNotFound) {
		raw = nil
	}
	counts, err := decodeNativeURLCounts(raw)
	if closer != nil {
		closer.Close()
	}
	if err != nil {
		return 0, 0, err
	}
	root := s.coldRoot
	if counts.Known > 1<<56 {
		return 0, 0, errors.New("receipt count exceeds the supported cache format")
	}
	if err = checkReceiptCacheSpace(filepath.Dir(root), uint64(newColdDirectoryScreen(nil, counts.Known).data)+counts.Known*coldDirectoryRecord); err != nil {
		return 0, 0, err
	}
	if _, err = os.Lstat(root); !os.IsNotExist(err) {
		return 0, 0, errors.New("preparation requires absent snapshot directory")
	}
	if err = os.Mkdir(root, 0700); err != nil {
		return 0, 0, err
	}
	sealed := false
	defer func() {
		if !sealed {
			err = errors.Join(err, os.RemoveAll(root))
			parent, openErr := os.Open(filepath.Dir(root))
			if openErr == nil {
				err = errors.Join(err, parent.Sync(), parent.Close())
			} else {
				err = errors.Join(err, openErr)
			}
		}
	}()
	if err = os.WriteFile(filepath.Join(root, "owner"), []byte(s.token), 0600); err != nil {
		return 0, 0, err
	}
	f, err := os.OpenFile(filepath.Join(root, "receipts.bin"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	w := newColdDirectoryWriter(newColdDirectoryScreen(f, counts.Known))
	it, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte{'U'}, UpperBound: []byte{'V'}})
	if err != nil {
		return 0, 0, err
	}
	defer it.Close()
	var total uint64
	for it.First(); it.Valid(); it.Next() {
		if err = ctx.Err(); err != nil {
			return rows, excluded, err
		}
		if total%128 == 0 {
			if err = fence(); err != nil {
				return rows, excluded, err
			}
			if progress != nil {
				if err = progress(total); err != nil {
					return rows, excluded, err
				}
			}
		}
		if total%65536 == 0 {
			if err = checkReceiptCacheSpace(root, 0); err != nil {
				return rows, excluded, err
			}
		}
		var row nativeURLReceipt
		if len(it.Value()) > maximumPageEventBytes {
			return rows, excluded, errors.New("receipt metadata exceeds the bounded preparation size")
		}
		if err = json.Unmarshal(it.Value(), &row); err != nil {
			return rows, excluded, err
		}
		key := it.Key()
		if len(key) != 33 || row.Host == "" || !owns(row.Host) {
			return rows, excluded, errors.New("receipt ownership mismatch")
		}
		if row.URI != "" {
			_, host, e := report.Normalize(row.URI)
			if e != nil || host != row.Host || !bytes.Equal(nativeURLKey(row.URI), key) {
				return rows, excluded, errors.New("receipt URL identity mismatch")
			}
		}
		total++
		if selector.matches(row.Host, key) {
			excluded++
			continue
		}
		if err = w.addReceipt(key[1:], row); err != nil {
			return rows, excluded, err
		}
		rows++
	}
	if err = it.Error(); err != nil {
		return rows, excluded, err
	}
	if total != counts.Known {
		return rows, excluded, fmt.Errorf("receipt count mismatch: %d != %d", total, counts.Known)
	}
	if err = fence(); err != nil {
		return rows, excluded, err
	}
	if progress != nil {
		if err = progress(total); err != nil {
			return rows, excluded, err
		}
	}
	if err = w.finish(); err != nil {
		return rows, excluded, err
	}
	if err = f.Sync(); err != nil {
		return rows, excluded, err
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return rows, excluded, err
	}
	h := sha256.New()
	var buffer [64 << 10]byte
	for {
		if err = ctx.Err(); err != nil {
			return rows, excluded, err
		}
		n, readErr := f.Read(buffer[:])
		h.Write(buffer[:n])
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return rows, excluded, readErr
		}
	}
	meta := coldSnapshotMeta{Version: 1, Owner: s.token, Policy: policy.Digest, DataSHA256: hex.EncodeToString(h.Sum(nil)), Records: counts.Known, Epoch: s.coldEpoch, Revision: view.coldRevision, Complete: excluded == 0}
	data, err := json.Marshal(meta)
	if err != nil {
		return rows, excluded, err
	}
	if err = os.WriteFile(filepath.Join(root, "meta.json"), data, 0600); err != nil {
		return rows, excluded, err
	}
	for _, name := range []string{"owner", "meta.json", ""} {
		n, e := os.Open(filepath.Join(root, name))
		if e != nil {
			return rows, excluded, e
		}
		err = errors.Join(n.Sync(), n.Close())
		if err != nil {
			return rows, excluded, err
		}
	}
	parent, err := os.Open(filepath.Dir(root))
	if err != nil {
		return rows, excluded, err
	}
	err = errors.Join(parent.Sync(), parent.Close())
	if err != nil {
		return rows, excluded, err
	}
	if err = s.sealColdSnapshot(ctx, meta); err != nil {
		return rows, excluded, err
	}
	sealed = true
	return rows, excluded, nil
}

func checkReceiptCacheSpace(path string, additional uint64) error {
	var disk syscall.Statfs_t
	if err := syscall.Statfs(path, &disk); err != nil {
		return err
	}
	const headroom = 64 << 20 // Same minimum as the existing frontier store.
	free := disk.Bavail * uint64(disk.Bsize)
	if free < headroom || additional > free-headroom {
		return errors.New("insufficient disk headroom for the derived receipt cache")
	}
	return nil
}
