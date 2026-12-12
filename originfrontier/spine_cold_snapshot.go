package originfrontier

// Optional cold snapshots accelerate receipt preparation. The ordinary shard
// database, synchronous mutations and replay receipts remain authoritative.
import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/crc32"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/protection"
)

var coldSnapshotSealKey = []byte("native-url/cold-snapshot-seal")

const nativeHistoryReaderCount = 4
const nativeHistoryScratchBytes = 16 << 10
const coldReaderBudget = nativeHistoryReaderCount * (nativeHistoryScratchBytes + 8)

type coldReadBuffer struct {
	busy atomic.Bool
	data [nativeHistoryScratchBytes]byte
}

type coldSnapshotMeta struct {
	Version int    `json:"version"`
	Owner   string `json:"owner"`
	Policy  string `json:"policy"`
	// Build checksum for explicit offline audits. Ordinary startup validates
	// ownership/seal and lookup validates directory identity and bucket CRC;
	// it must not scan all retained history before workers can start.
	DataSHA256 string `json:"data_sha256"`
	Records    uint64 `json:"records"`
	Epoch      string `json:"epoch"`
	Revision   uint64 `json:"revision"`
	Complete   bool   `json:"complete,omitempty"`
}

func coldSnapshotRoot(path string) string {
	return filepath.Join(filepath.Dir(path), "cold-receipts-"+strings.TrimSuffix(filepath.Base(path), ".pebble"))
}

func (m coldSnapshotMeta) seal() string {
	raw, _ := json.Marshal(m)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type coldSnapshot struct {
	reader                                         coldDirectoryScreen
	meta                                           coldSnapshotMeta
	root                                           string
	policy                                         *protection.Policy
	disabled                                       atomic.Bool
	closed                                         atomic.Bool
	positiveOnly                                   atomic.Bool
	hits, misses, dirtyReads, failures, markedBits atomic.Int64
	// The shard writer marks changes; independent snapshot readers observe
	// them atomically. Scratch remains private to the existing shard writer.
	// Concurrent cleanup disables/closes the file, never frees these arrays.
	dirty                    []atomic.Uint64
	mask                     uint64
	scratch                  [64 << 10]byte
	pendingErase             bool
	eraseMarked              bool
	releaseBudget            func()
	readBuffers              [nativeHistoryReaderCount]coldReadBuffer
	readFallbacks            atomic.Int64
	readTiming, policyTiming spineReadCounts
}

func coldSnapshotReserve(cacheMiB int) int64 {
	budget := uint64(max(64<<10, min(4<<20, (cacheMiB<<20)/16)))
	return int64(1) << (bits.Len64(budget) - 1)
}

func openColdSnapshot(path, owner string, db *pebble.DB, policy *protection.Policy, cacheMiB int, cache *pebble.Cache) (*coldSnapshot, bool, error) {
	raw, c, err := db.Get(coldSnapshotSealKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	seal := string(raw)
	c.Close()
	var checkpoint coldCheckpointSeal
	if strings.HasPrefix(seal, "{") {
		if err = json.Unmarshal([]byte(seal), &checkpoint); err != nil || checkpoint.Version != 2 {
			return nil, true, errors.New("unsupported cold checkpoint seal")
		}
		seal = checkpoint.BaseSeal
	}
	root := coldSnapshotRoot(path)
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, true, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, true, errors.New("cold snapshot directory must be owned regular storage")
	}
	// Physical erasure precedes the primary transaction. A durable marker
	// rejects this derived copy after a crash even if that transaction failed
	// before invalidating its old seal. Checking it is independent of history.
	if _, e := os.Lstat(filepath.Join(root, "erasing")); e == nil {
		return nil, true, nil
	} else if !os.IsNotExist(e) {
		return nil, true, e
	}
	for _, name := range []string{"owner", "meta.json", "receipts.bin"} {
		st, err := os.Lstat(filepath.Join(root, name))
		if os.IsNotExist(err) {
			return nil, true, nil
		}
		if err != nil {
			return nil, true, err
		}
		if !st.Mode().IsRegular() {
			return nil, true, errors.New("cold snapshot files must be regular files")
		}
	}
	marker, err := os.ReadFile(filepath.Join(root, "owner"))
	if err != nil || string(marker) != owner {
		return nil, true, errors.New("cold snapshot ownership mismatch")
	}
	raw, err = os.ReadFile(filepath.Join(root, "meta.json"))
	if err != nil {
		return nil, true, err
	}
	var meta coldSnapshotMeta
	if err = json.Unmarshal(raw, &meta); err != nil {
		return nil, true, err
	}
	if meta.Version != 1 || meta.Owner != owner || meta.Records > 1<<56 || meta.seal() != seal || meta.Policy != policy.DestinationDigest() {
		return nil, true, nil
	}
	f, err := os.OpenFile(filepath.Join(root, "receipts.bin"), os.O_RDWR, 0)
	if err != nil {
		return nil, true, err
	}
	reader := newColdDirectoryScreen(f, meta.Records)
	st, err := f.Stat()
	buildHash, hashErr := hex.DecodeString(meta.DataSHA256)
	if err != nil || hashErr != nil || len(buildHash) != sha256.Size || st.Size() < reader.data || uint64(st.Size()-reader.data) > meta.Records*coldDirectoryRecord {
		f.Close()
		return nil, true, errors.New("cold snapshot layout mismatch")
	}
	if meta.Complete && uint64(st.Size()-reader.data) != meta.Records*coldDirectoryRecord {
		f.Close()
		return nil, true, errors.New("cold snapshot coverage mismatch")
	}
	words := int(coldSnapshotReserve(cacheMiB)) / 8
	if words < 1 || words&(words-1) != 0 {
		f.Close()
		return nil, true, errors.New("cold snapshot requires a power-of-two filter budget")
	}
	// Reserve only memory actually retained by a valid snapshot. Inactive
	// files must not shrink the database cache, and no future second filter
	// is charged before it exists.
	release := cache.Reserve(words*8 + coldReaderBudget)
	snapshot := &coldSnapshot{reader: reader, meta: meta, root: root, policy: policy, dirty: make([]atomic.Uint64, words), mask: uint64(words*64 - 1), releaseBudget: release}
	if checkpoint.Version == 2 {
		if err := snapshot.loadDirtyCheckpoint(checkpoint); err != nil {
			snapshot.close()
			release()
			return nil, true, err
		}
	}
	return snapshot, true, nil
}

func (c *coldSnapshot) acquireReadBuffer() *coldReadBuffer {
	for i := range c.readBuffers {
		if c.readBuffers[i].busy.CompareAndSwap(false, true) {
			return &c.readBuffers[i]
		}
	}
	c.readFallbacks.Add(1)
	return nil
}

func (c *coldSnapshot) mark(key []byte) {
	if c == nil || c.disabled.Load() {
		return
	}
	if len(key) != 33 || key[0] != 'U' {
		c.disabled.Store(true)
		return
	}
	for at := 1; at < 33; at += 8 {
		bit := binary.BigEndian.Uint64(key[at:at+8]) & c.mask
		word := bit / 64
		mask := uint64(1) << (bit % 64)
		if c.dirty[word].Or(mask)&mask == 0 {
			c.markedBits.Add(1)
		}
	}
}

func (c *coldSnapshot) isDirty(key []byte) bool {
	for at := 1; at < 33; at += 8 {
		bit := binary.BigEndian.Uint64(key[at:at+8]) & c.mask
		if c.dirty[bit/64].Load()&(uint64(1)<<(bit%64)) == 0 {
			return false
		}
	}
	return true
}

// An optional cache failure returns to the authoritative snapshot. It must
// never invent a miss or make a failed cache a failed crawl.
func (c *coldSnapshot) receipt(key []byte, host, uri string) (nativeURLReceipt, bool, bool) {
	if c == nil {
		return nativeURLReceipt{}, false, false
	}
	return c.receiptWithScratch(key, host, uri, c.scratch[:])
}

func (c *coldSnapshot) receiptWithScratch(key []byte, host, uri string, scratch []byte) (nativeURLReceipt, bool, bool) {
	if c == nil || c.disabled.Load() || len(key) != 33 || key[0] != 'U' {
		return nativeURLReceipt{}, false, false
	}
	if c.isDirty(key) {
		c.dirtyReads.Add(1)
		return nativeURLReceipt{}, false, false
	}
	readStarted := time.Now()
	row, present, err := c.reader.receipt(key[1:], host, uri, scratch)
	c.readTiming.observe(time.Since(readStarted), err)
	if err != nil || c.disabled.Load() {
		c.failures.Add(1)
		return nativeURLReceipt{}, false, false
	}
	// A purge can change the file after a reader pinned an older database
	// view. Recheck after I/O and use that pinned view for any changed key.
	if c.isDirty(key) {
		c.dirtyReads.Add(1)
		return nativeURLReceipt{}, false, false
	}
	policyStarted := time.Now()
	digest := c.policy.DestinationDigest()
	c.policyTiming.observe(time.Since(policyStarted), nil)
	if c.meta.Policy != digest {
		c.positiveOnly.Store(true)
	}
	if !present && (c.positiveOnly.Load() || !c.meta.Complete) {
		return nativeURLReceipt{}, false, false
	}
	if present {
		c.hits.Add(1)
	} else {
		c.misses.Add(1)
	}
	return row, present, true
}

// A positive URI proof needs no policy digest or negative-answer certificate.
// It authorizes no request or write. Dirty keys, purges and cache failures
// simply leave the ordinary durable delivery path responsible for the input.
func (c *coldSnapshot) retainsURI(key []byte, host, uri string, scratch []byte) bool {
	if c == nil || c.disabled.Load() || len(key) != 33 || key[0] != 'U' || c.isDirty(key) {
		return false
	}
	started := time.Now()
	row, present, err := c.reader.receipt(key[1:], host, uri, scratch)
	c.readTiming.observe(time.Since(started), err)
	if err != nil {
		c.failures.Add(1)
		return false
	}
	return present && row.URI == uri && row.ID > 0 && !c.disabled.Load() && !c.isDirty(key)
}

func (c *coldSnapshot) close() error {
	if c == nil {
		return nil
	}
	c.disabled.Store(true)
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.reader.file.Close()
}

func (s *SpineStore) dropColdSnapshot() error {
	if s.cold != nil {
		if err := s.cold.close(); err != nil {
			s.cold.failures.Add(1)
		}
	}
	return removeOwnedColdSnapshot(s.coldRoot, s.token)
}

func (s *SpineStore) cleanInactiveColdSnapshot() error {
	if s.cold == nil || s.cold.disabled.Load() {
		return s.dropColdSnapshot()
	}
	return nil
}

func removeOwnedColdSnapshot(root, token string) error {
	if root != "" {
		owner, e := os.ReadFile(filepath.Join(root, "owner"))
		if os.IsNotExist(e) {
			if _, stat := os.Lstat(root); os.IsNotExist(stat) {
				return nil
			}
		}
		if e != nil || string(owner) != token {
			return errors.New("cold snapshot cleanup ownership is unavailable")
		}
		if err := os.RemoveAll(root); err != nil {
			return err
		}
		parent, err := os.Open(filepath.Dir(root))
		if err != nil {
			return err
		}
		return errors.Join(parent.Sync(), parent.Close())
	}
	return nil
}

func (s *SpineStore) sealColdSnapshot(ctx context.Context, meta coldSnapshotMeta) error {
	if meta.Version != 1 || meta.Owner != s.token || meta.Policy != s.policy.DestinationDigest() {
		return errors.New("cold snapshot owner or policy changed")
	}
	return s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
		if meta.Epoch != s.coldEpoch || meta.Revision != view.coldRevision {
			return errors.New("cold snapshot source changed")
		}
		if meta.Policy != s.policy.DestinationDigest() {
			return protection.ErrChanged
		}
		if err := batch.Set(coldSnapshotSealKey, []byte(meta.seal()), nil); err != nil {
			return err
		}
		view.coldSealPresent = true
		return s.requireFormat(batch, 23)
	}}).err
}

func (s *SpineStore) verifyColdPolicy() error {
	if s.cold != nil && !s.cold.disabled.Load() && s.cold.meta.Policy != s.policy.DestinationDigest() {
		// A relaxed policy may allow records excluded from the old snapshot.
		// Positive matches remain hints under the ordinary policy/write fences;
		// negative matches must be read from the authoritative database.
		s.cold.positiveOnly.Store(true)
	}
	return nil
}

// Called by the existing shard writer before an authoritative delete. Cache
// deletion may happen early: disabling negative answers makes rollback safe.
func (c *coldSnapshot) erase(key []byte) error {
	if c == nil || c.disabled.Load() {
		return nil
	}
	defer clear(c.scratch[:])
	row, err := c.reader.find(key[1:], c.scratch[:])
	if err != nil {
		return err
	}
	if row == nil {
		return nil
	}
	if err = c.markErasing(); err != nil {
		return err
	}
	c.positiveOnly.Store(true)
	bucket := c.reader.bucket(key[1:])
	var entry [coldRawDirectoryEntry]byte
	if _, err = c.reader.file.ReadAt(entry[:], int64(bucket)*coldRawDirectoryEntry); err != nil {
		return err
	}
	start, end := binary.BigEndian.Uint64(entry[:8]), binary.BigEndian.Uint64(entry[8:16])
	size := int(end - start)
	raw := c.scratch[:size]
	at := -1
	for i := 0; i < size; i += coldDirectoryRecord {
		if string(raw[i:i+32]) == string(key[1:]) {
			at = i
			break
		}
	}
	if at < 0 {
		return errors.New("cold erase lost verified record")
	}
	copy(raw[at:], raw[at+coldDirectoryRecord:])
	clear(raw[size-coldDirectoryRecord:])
	if _, err = c.reader.file.WriteAt(raw, c.reader.data+int64(start)); err != nil {
		return err
	}
	end -= coldDirectoryRecord
	binary.BigEndian.PutUint64(entry[8:16], end)
	binary.BigEndian.PutUint32(entry[16:20], crc32.Checksum(raw[:size-coldDirectoryRecord], coldReceiptCRC))
	binary.BigEndian.PutUint32(entry[20:24], coldRawEntryCRC(entry[:], bucket))
	if _, err = c.reader.file.WriteAt(entry[:], int64(bucket)*coldRawDirectoryEntry); err != nil {
		return err
	}
	c.pendingErase = true
	return nil
}

func (c *coldSnapshot) markErasing() error {
	if c.eraseMarked {
		return nil
	}
	path := filepath.Join(c.root, "erasing")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("invalid cold erasure marker")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(c.root)
	if err != nil {
		return err
	}
	if err = errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	c.eraseMarked = true
	return nil
}

func (s *SpineStore) syncColdErases() error {
	if s.cold == nil || !s.cold.pendingErase {
		return nil
	}
	if err := s.cold.reader.file.Sync(); err != nil {
		if drop := s.dropColdSnapshot(); drop != nil {
			return errors.Join(err, drop)
		}
	}
	s.cold.pendingErase = false
	return nil
}
