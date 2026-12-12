package originfrontier

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/bits"
	"os"
	"path/filepath"
)

// Version 2 binds an immutable base to a bounded dirty bitmap. Primary U
// mutations still invalidate this seal in their own synchronous transaction.
// A crash therefore falls back to the authoritative database; only a clean,
// quiescent shard owner can publish a reusable dirty bitmap at shutdown.
// Older readers reject the envelope as a nonmatching optional-cache seal.
type coldCheckpointSeal struct {
	Version     int    `json:"version"`
	BaseSeal    string `json:"base_seal"`
	DirtySHA256 string `json:"dirty_sha256"`
	Words       int    `json:"words"`
}

func (c *coldSnapshot) loadDirtyCheckpoint(seal coldCheckpointSeal) error {
	if seal.Words != len(c.dirty) || seal.Words < 1 || seal.Words > (4<<20)/8 {
		return errors.New("cold checkpoint memory budget mismatch")
	}
	path := filepath.Join(c.root, "dirty.bin")
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != int64(seal.Words)*8 {
		return errors.New("cold checkpoint must be a bounded regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	var buffer [64 << 10]byte
	for start := 0; start < seal.Words; {
		words := min(len(buffer)/8, seal.Words-start)
		raw := buffer[:words*8]
		if _, err = io.ReadFull(f, raw); err != nil {
			return err
		}
		hash.Write(raw)
		for i := 0; i < words; i++ {
			value := binary.BigEndian.Uint64(raw[i*8 : i*8+8])
			c.dirty[start+i].Store(value)
			c.markedBits.Add(int64(bits.OnesCount64(value)))
		}
		start += words
	}
	if hex.EncodeToString(hash.Sum(nil)) != seal.DirtySHA256 {
		return errors.New("cold checkpoint checksum mismatch")
	}
	return nil
}

// Called by the existing shard owner after it stops accepting mutations, before
// closing the primary database. Startup reads at most the configured bitmap
// budget, regardless of the number of retained URL receipts.
func (s *SpineStore) checkpointColdSnapshot() error {
	c := s.cold
	view := s.view.Load()
	if c == nil || c.disabled.Load() || c.closed.Load() || c.eraseMarked || s.failure.Load() != nil || view.Frozen || view.coldSealPresent {
		return nil
	}
	if c.meta.Policy != s.policy.DestinationDigest() {
		return nil
	}
	// Physical erasure can precede a failed database commit. Its durable
	// marker always wins over a clean-close certificate.
	if _, err := os.Lstat(filepath.Join(c.root, "erasing")); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	file, err := os.CreateTemp(c.root, ".dirty-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	hash := sha256.New()
	var buffer [64 << 10]byte
	for start := 0; start < len(c.dirty); {
		words := min(len(buffer)/8, len(c.dirty)-start)
		raw := buffer[:words*8]
		for i := 0; i < words; i++ {
			binary.BigEndian.PutUint64(raw[i*8:i*8+8], c.dirty[start+i].Load())
		}
		n, writeErr := file.Write(raw)
		if writeErr == nil && n != len(raw) {
			writeErr = io.ErrShortWrite
		}
		if writeErr != nil {
			return errors.Join(writeErr, file.Close())
		}
		hash.Write(raw)
		start += words
	}
	if err = errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(c.root, "dirty.bin")); err != nil {
		return err
	}
	dir, err := os.Open(c.root)
	if err != nil {
		return err
	}
	if err = errors.Join(dir.Sync(), dir.Close()); err != nil {
		return err
	}
	seal, err := json.Marshal(coldCheckpointSeal{Version: 2, BaseSeal: c.meta.seal(), DirtySHA256: hex.EncodeToString(hash.Sum(nil)), Words: len(c.dirty)})
	if err != nil {
		return err
	}
	return s.policy.GuardDestinationDigest(c.meta.Policy, func() error {
		batch := s.db.NewBatch()
		defer batch.Close()
		if err := batch.Set(coldSnapshotSealKey, seal, nil); err != nil {
			return err
		}
		s.syncCommits.Add(1)
		return s.commitBatch(batch)
	})
}
