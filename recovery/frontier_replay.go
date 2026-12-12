package recovery

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/protection"
)

// FrontierReplay is a logical, current-version capture, not a physical backup.
// Projection uses the ordinary purge protocol before export. Source and emitted
// hashes must match; filtering serialized rows would corrupt durable counters.
type FrontierReplay struct {
	Kind         string `json:"kind"`
	Version      int    `json:"version,omitempty"`
	Policy       string `json:"policy,omitempty"`
	Key          []byte `json:"key,omitempty"`
	Value        []byte `json:"value,omitempty"`
	Expires      uint64 `json:"expires,omitempty"`
	Records      int64  `json:"records,omitempty"`
	Omitted      int64  `json:"omitted,omitempty"`
	Modified     int64  `json:"modified,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	SourceSHA256 string `json:"source_sha256,omitempty"`
	Dataset      string `json:"dataset,omitempty"`
}

func replayDigest(h hash.Hash, key, value []byte, expires uint64) {
	var n [8]byte
	for _, b := range [][]byte{key, value} {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	binary.BigEndian.PutUint64(n[:], expires)
	h.Write(n[:])
}

// ExportFrontierReplay requires exclusive offline ownership, obtained through
// Badger's normal lock. It never opens a changing database with BypassLockGuard.
// It rejects plaintext and unknown metadata before transferring each record.
func ExportFrontierReplay(ctx context.Context, path string, out io.Writer, policy protection.RecoveryPolicy) (result FrontierReplay, err error) {
	return ExportReplayDatabase(ctx, path, "frontier", out, policy)
}

// ExportReplayDatabase supports only the three run-owned scheduling databases.
func ExportReplayDatabase(ctx context.Context, path, dataset string, out io.Writer, policy protection.RecoveryPolicy) (result FrontierReplay, err error) {
	if dataset != "frontier" && dataset != "requests" && dataset != "source_progress" {
		return result, fmt.Errorf("unsupported replay database")
	}
	if err = policy.Validate(); err != nil {
		return result, err
	}
	if _, err = os.Stat(filepath.Join(path, "MANIFEST")); err != nil {
		return result, err
	}
	log := &textAuditLogger{}
	db, err := badger.Open(badger.DefaultOptions(path).WithLogger(log).WithReadOnly(true).WithBlockCacheSize(16 << 20).WithIndexCacheSize(16 << 20))
	if err != nil {
		return result, err
	}
	defer func() {
		if e := db.Close(); err == nil {
			err = e
		}
	}()
	z, err := gzip.NewWriterLevel(out, gzip.BestSpeed)
	if err != nil {
		return result, err
	}
	enc := json.NewEncoder(z)
	if err = enc.Encode(FrontierReplay{Kind: "header", Version: 1, Policy: policy.Digest, Dataset: dataset}); err != nil {
		return result, err
	}
	result = FrontierReplay{Kind: "complete", Version: 1, Policy: policy.Digest, Dataset: dataset}
	source, clean := sha256.New(), sha256.New()
	match := protection.NewMatcher(policy.Entries, policy.Targets).Matches
	visit := func(key string, stored, decoded []byte, expires uint64) error {
		replayDigest(source, []byte(key), stored, expires)
		if decoded != nil {
			if e := inspectTextMetadata(decoded, nil); e != nil {
				return e
			}
		}
		if protection.References(key, match) {
			return fmt.Errorf("snapshot requires protection cleanup before export")
		}
		if decoded != nil {
			_, changed, e := protection.SanitizeJSON(decoded, match)
			if e != nil {
				return e
			}
			if changed {
				return fmt.Errorf("snapshot requires protection cleanup before export")
			}
		}
		if e := enc.Encode(FrontierReplay{Kind: "record", Key: []byte(key), Value: stored, Expires: expires}); e != nil {
			return e
		}
		replayDigest(clean, []byte(key), stored, expires)
		result.Records++
		return nil
	}
	err = visitReplayMetadata(ctx, db, dataset, visit)
	if err != nil {
		return result, err
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if err = log.check(); err != nil {
		return result, err
	}
	result.SHA256 = hex.EncodeToString(clean.Sum(nil))
	result.SourceSHA256 = hex.EncodeToString(source.Sum(nil))
	if err = enc.Encode(result); err != nil {
		return result, err
	}
	err = z.Close()
	return result, err
}

// RestoreFrontierReplay promotes only a complete, checksum-verified database.
// Existing destinations are never replaced. A failed import is disposable and
// cannot be mistaken for a usable captured frontier.
func RestoreFrontierReplay(ctx context.Context, path string, in io.Reader) (result FrontierReplay, err error) {
	if _, e := os.Lstat(path); !os.IsNotExist(e) {
		return result, fmt.Errorf("replay destination must not exist")
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return result, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(path), ".frontier-replay-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(tmp)
	db, err := badger.Open(badger.DefaultOptions(tmp).WithLogger(nil).WithSyncWrites(true).WithBlockCacheSize(32 << 20).WithIndexCacheSize(16 << 20).WithNumMemtables(2))
	if err != nil {
		return result, err
	}
	closed := false
	defer func() {
		if !closed {
			db.Close()
		}
	}()
	z, err := gzip.NewReader(in)
	if err != nil {
		return result, err
	}
	defer z.Close()
	dec := json.NewDecoder(z)
	var header FrontierReplay
	if err = dec.Decode(&header); err != nil {
		return result, err
	}
	if header.Kind != "header" || header.Version != 1 || len(header.Policy) != 64 || (header.Dataset != "frontier" && header.Dataset != "requests" && header.Dataset != "source_progress") {
		return result, fmt.Errorf("unsupported replay header")
	}
	digest := sha256.New()
	tx := db.NewTransaction(true)
	defer func() { tx.Discard() }()
	count, pending := int64(0), 0
	previous := ""
	for {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		var row FrontierReplay
		if err = dec.Decode(&row); err != nil {
			return result, err
		}
		if row.Kind == "complete" {
			if row.Version != 1 || row.Policy != header.Policy || row.Dataset != header.Dataset || row.Records != count || row.SHA256 != hex.EncodeToString(digest.Sum(nil)) {
				return result, fmt.Errorf("replay integrity mismatch")
			}
			var extra interface{}
			if e := dec.Decode(&extra); e != io.EOF {
				return result, fmt.Errorf("replay trailing data or damaged compression")
			}
			result = row
			break
		}
		if row.Kind != "record" || len(row.Key) == 0 || count > 0 && strings.Compare(string(row.Key), previous) <= 0 {
			return result, fmt.Errorf("unordered or invalid replay record")
		}
		previous = string(row.Key)
		entry := badger.NewEntry(row.Key, row.Value)
		entry.ExpiresAt = row.Expires
		err = tx.SetEntry(entry)
		if err == badger.ErrTxnTooBig && pending > 0 {
			if err = tx.Commit(); err != nil {
				return result, err
			}
			tx = db.NewTransaction(true)
			pending = 0
			err = tx.SetEntry(entry)
		}
		if err != nil {
			return result, err
		}
		count++
		pending++
		replayDigest(digest, row.Key, row.Value, row.Expires)
		if pending == 128 {
			if err = tx.Commit(); err != nil {
				return result, err
			}
			tx = db.NewTransaction(true)
			pending = 0
		}
	}
	if err = tx.Commit(); err != nil {
		return result, err
	}
	if err = db.Close(); err != nil {
		return result, err
	}
	closed = true
	if err = os.Rename(tmp, path); err != nil {
		return result, err
	}
	return result, nil
}

func visitReplayMetadata(ctx context.Context, db *badger.DB, dataset string, visit func(string, []byte, []byte, uint64) error) error {
	if dataset == "frontier" {
		return frontier.InspectMetadataRecords(ctx, db, visit)
	} else {
		return db.View(func(tx *badger.Txn) error {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			defer it.Close()
			for it.Rewind(); it.Valid(); it.Next() {
				if e := ctx.Err(); e != nil {
					return e
				}
				item := it.Item()
				key := string(item.Key())
				if item.UserMeta() != 0 {
					return fmt.Errorf("unsupported replay user metadata")
				}
				if dataset == "requests" {
					prefix, _, _ := strings.Cut(key, "\x00")
					if prefix != "pending" && prefix != "active" && prefix != "active_ready" && prefix != "count" && prefix != "outputs" && !strings.Contains(key, "\x00http") {
						return fmt.Errorf("unsupported request queue key")
					}
				}
				if e := item.Value(func(raw []byte) error {
					decoded := raw
					if len(raw) == 0 || len(raw) == 1 && raw[0] == 1 {
						decoded = nil
					}
					return visit(key, raw, decoded, item.ExpiresAt())
				}); e != nil {
					return e
				}
			}
			return nil
		})
	}
}
