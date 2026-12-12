package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

type ReplayEvidenceClone struct {
	Complete    bool             `json:"complete"`
	Records     int64            `json:"records_before_cleanup"`
	StoredBytes int64            `json:"bytes_before_cleanup"`
	SHA256      string           `json:"logical_sha256_before_cleanup"`
	Namespaces  map[string]int64 `json:"namespaces"`
	Policy      string           `json:"policy_digest"`
}

var replayEvidencePrefixes = []string{
	"hash/", "reward/", "site_reward/",
	"trap/allow/", "trap/blocked/", "trap/family/", "trap/band/", "trap/gateway/", "trap/gateway-member/", "trap/evidence-receipt/", "trap/outcome-receipt/",
	"repeated/band/", "repeated/bucket/", "repeated/family/", "repeated/site/",
	"repeated/page/", "repeated/source/", "repeated/member/", "repeated/coverage/",
	"repeated/projection/",
}
var replayEvidenceScalars = map[string]bool{
	"meta/sequence": true, "meta/dispatched": true, "meta/outcomes": true, "meta/unique_html": true, "meta/failed_fetches": true, "meta/retries_scheduled": true, "meta/policy_skips": true, "meta/cleaned": true, "meta/budget_rejected": true, "meta/capacity_deferrals": true,
	"repeated/revision": true, "repeated/projected": true,
	"repeated/source_sequence": true, "repeated/dispatch_step": true,
}

// CloneReplayEvidence creates an isolated metadata-only feature owner from a
// captured, exclusively owned store. URL lifecycle, scheduling, staging, response
// objects and queue records are not copied. The destination remains quarantined
// until current-policy cleanup AND verification finish; failures never return a
// complete proof. An interrupted destination is not automatically reused.
func (s *Store) CloneReplayEvidence(ctx context.Context, destination string, policy *protection.Policy, progress func(int64)) (proof ReplayEvidenceClone, err error) {
	if policy == nil {
		return proof, errors.New("current protection owner required")
	}
	from, err := filepath.Abs(s.params.Path)
	if err != nil {
		return proof, err
	}
	to, err := filepath.Abs(destination)
	if err != nil {
		return proof, err
	}
	if from == to || strings.HasPrefix(to, from+string(filepath.Separator)) {
		return proof, errors.New("evidence clone must be outside source storage")
	}
	if err = os.Mkdir(to, 0700); err != nil {
		return proof, err
	}
	p := s.params
	p.Path = to
	p.CacheBudgetMB = 32
	target, err := OpenStore(p)
	if err != nil {
		return proof, err
	}
	defer func() {
		if e := target.Close(); err == nil {
			err = e
		}
		if err != nil {
			proof.Complete = false
		}
	}()
	proof.Namespaces = map[string]int64{}
	digest := sha256.New()
	var lengths [8]byte
	var batch []struct {
		key, raw []byte
		expires  uint64
	}
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		entries := batch
		_, err := target.updateBoundedAfterCommit(len(entries), func(tx *badger.Txn, n int) (int, error) {
			for _, entry := range entries[:n] {
				if err := ctx.Err(); err != nil {
					return 0, err
				}
				e := badger.NewEntry(entry.key, entry.raw)
				e.ExpiresAt = entry.expires
				if err := tx.SetEntry(e); err != nil {
					return 0, err
				}
			}
			return n, nil
		}, func(n int) { entries = entries[n:] })
		if err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}
	err = s.view(func(tx *badger.Txn) error {
		copyItem := func(item *badger.Item) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			key := item.KeyCopy(nil)
			raw, err := item.ValueCopy(nil)
			if err != nil {
				return err
			}
			// The allowlist contains detector fingerprints/measurements and scalar
			// ledgers only. No primary page analysis, objects or configured credentials.
			for _, field := range [][]byte{key, raw} {
				binary.BigEndian.PutUint64(lengths[:], uint64(len(field)))
				digest.Write(lengths[:])
				digest.Write(field)
			}
			binary.BigEndian.PutUint64(lengths[:], item.ExpiresAt())
			digest.Write(lengths[:])
			proof.Records++
			proof.StoredBytes += int64(len(key) + len(raw))
			namespace, _, _ := strings.Cut(string(key), "/")
			proof.Namespaces[namespace]++
			batch = append(batch, struct {
				key, raw []byte
				expires  uint64
			}{key, raw, item.ExpiresAt()})
			if len(batch) == 128 {
				if err = flush(); err != nil {
					return err
				}
				if progress != nil {
					progress(proof.Records)
				}
			}
			return nil
		}
		for _, prefix := range replayEvidencePrefixes {
			opts := badger.DefaultIteratorOptions
			opts.PrefetchValues = false
			opts.Prefix = []byte(prefix)
			it := tx.NewIterator(opts)
			for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); it.Next() {
				if err := copyItem(it.Item()); err != nil {
					it.Close()
					return err
				}
			}
			it.Close()
		}
		var scalarKeys []string
		for key := range replayEvidenceScalars {
			scalarKeys = append(scalarKeys, key)
		}
		sort.Strings(scalarKeys)
		for _, key := range scalarKeys {
			item, err := tx.Get([]byte(key))
			if err == badger.ErrKeyNotFound {
				continue
			}
			if err != nil {
				return err
			}
			if err = copyItem(item); err != nil {
				return err
			}
		}
		return flush()
	})
	if err != nil {
		return proof, err
	}
	proof.SHA256 = hex.EncodeToString(digest.Sum(nil))
	target.SetProtection(policy)
	captured := policy.RecoveryPolicy()
	proof.Policy = captured.Digest
	match := protection.NewMatcher(captured.Entries, captured.Targets).Matches
	if err = target.PurgeMatching(ctx, match); err != nil {
		return proof, err
	}
	if err = target.VerifyNoMatches(ctx, match); err != nil {
		return proof, err
	}
	if policy.DestinationDigest() != captured.Digest {
		return proof, protection.ErrChanged
	}
	proof.Complete = true
	return proof, nil
}
