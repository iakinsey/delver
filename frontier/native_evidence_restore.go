package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

// NativeEvidenceRestoreReader is an optional paused administration capability;
// worker resources and messages do not implement it.
type NativeEvidenceRestoreReader interface {
	io.Closer
	NextPage(context.Context, int) (NativeEvidenceRestorePage, error)
}
type NativeEvidenceRestorePage struct {
	Rows    []ReplayDetectorRecord
	Cursor  string
	Scanned int
	Done    bool
}

// RestoreNativeEvidence projects declared detector records, never saved bodies.
// Encoding and policy inspection precede the bounded synchronous transaction.
// The paused operation resets stale legacy evidence before streaming all owners.
func (s *MigrationSource) RestoreNativeEvidence(ctx context.Context, job, page string, rows []ReplayDetectorRecord) error {
	if job == "" || len(job) > 256 || page == "" || len(page) > 256 || len(rows) < 1 || len(rows) > 128 {
		return errors.New("bounded detector restore and stable identities required")
	}
	if e := ctx.Err(); e != nil {
		return e
	}
	if s.store.policy == nil {
		return errors.New("current protection policy required for detector restore")
	}
	policy := s.store.policy.RecoveryPolicy()
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	blocked := func(raw string) bool { return matcher.Matches(raw) || matcher.MatchesDomain(raw) }
	type prepared struct {
		key                string
		value              []byte
		expires            uint64
		sourceID           int64
		familyID, bucketID string
		signature          []uint64
		repeated           bool
	}
	preparedRows := make([]prepared, 0, len(rows))
	rawSize, encodedSize := 0, 0
	for _, row := range rows {
		if e := ctx.Err(); e != nil {
			return e
		}
		rawSize += len(row.Value)
		if rawSize > maxFamilyDecoded {
			return errors.New("detector restore exceeds existing decode bound")
		}
		if e := ValidateReplayDetectorRecord(row.Key, row.Value); e != nil {
			return e
		}
		for _, part := range strings.Split(row.Key, "/") {
			if blocked(part) {
				return protection.ErrBlocked
			}
		}
		_, changed, e := protection.SanitizeJSON(row.Value, blocked)
		if e != nil {
			return e
		}
		if changed {
			return protection.ErrBlocked
		}
		var familyID, bucketID string
		var signature []uint64
		repeated := strings.HasPrefix(row.Key, "repeated/family/")
		valueRaw := row.Value
		if repeated {
			var family repeatedFamily
			if e = json.Unmarshal(row.Value, &family); e != nil {
				return e
			}
			if len(family.Prototype.Structure) > 0 {
				if len(family.Prototype.Structure) != 64 || family.ID != strings.TrimPrefix(row.Key, "repeated/family/") {
					return errors.New("invalid restored repeated family lookup")
				}
				familyID = family.ID
				signature = family.Prototype.Structure
				bucketID = repeatedDigest(signature)
				family.Bucket = bucketID
				valueRaw, e = json.Marshal(family)
				if e != nil {
					return e
				}
			}
		} else if strings.HasPrefix(row.Key, "trap/family/") {
			var family TrapFamily
			if e = json.Unmarshal(row.Value, &family); e != nil {
				return e
			}
			if len(family.Signature) > 0 {
				if len(family.Signature) != 64 || family.ID != strings.TrimPrefix(row.Key, "trap/family/") {
					return errors.New("invalid restored trap family lookup")
				}
				familyID = family.ID
				signature = family.Signature
			}
		}
		value, e := encodeStored(row.Key, valueRaw)
		if e != nil {
			return e
		}
		encodedSize += len(value) + len(row.Key)
		if encodedSize > 4<<20 {
			return errors.New("encoded detector restore exceeds bounded transaction")
		}
		var id int64
		if strings.HasPrefix(row.Key, "repeated/page/") || strings.HasPrefix(row.Key, "repeated/source/") {
			var source repeatedPage
			if e = json.Unmarshal(row.Value, &source); e != nil {
				return e
			}
			if source.ID < 0 {
				return errors.New("invalid restored source identity")
			}
			id = source.ID
		}
		preparedRows = append(preparedRows, prepared{key: row.Key, value: value, expires: row.ExpiresAt, sourceID: id, familyID: familyID, bucketID: bucketID, signature: signature, repeated: repeated})
	}
	payload, e := json.Marshal(rows)
	if e != nil {
		return e
	}
	digest := sha256.Sum256(payload)
	receipt := fmt.Sprintf("%sevidence/%x", nativeRestorePrefix(job), sha256.Sum256([]byte(page)))
	return s.store.policy.GuardDestinationDigest(policy.Digest, func() error {
		store := s.store
		store.mu.Lock()
		defer store.mu.Unlock()
		if e := store.checkDisk(); e != nil {
			return e
		}
		return store.update(func(tx *badger.Txn) error {
			var prior [32]byte
			if e := read(tx, receipt, &prior); e == nil {
				if prior != digest {
					return errors.New("detector restore replay changed input")
				}
				return ctx.Err()
			} else if !errors.Is(e, badger.ErrKeyNotFound) {
				return e
			}
			var sequence int64
			if e := read(tx, "repeated/source_sequence", &sequence); e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
				return e
			}
			for _, row := range preparedRows {
				if e := ctx.Err(); e != nil {
					return e
				}
				entry := badger.NewEntry([]byte(row.key), row.value)
				entry.ExpiresAt = row.expires
				if e := tx.SetEntry(entry); e != nil {
					return e
				}
				sequence = max(sequence, row.sourceID)
				if len(row.signature) == 64 {
					namespace := "trap/band/"
					id := row.familyID
					if row.repeated {
						namespace = "repeated/band/"
						id = row.bucketID
						var bucket repeatedBucket
						if e := read(tx, "repeated/bucket/"+id, &bucket); e != nil && !errors.Is(e, badger.ErrKeyNotFound) {
							return e
						}
						bucket.Signature = row.signature
						found := false
						for _, family := range bucket.Families {
							found = found || family == row.familyID
						}
						if !found {
							bucket.Families = append(bucket.Families, row.familyID)
						}
						limit := store.repeatedSettings().FamilyWindow
						if limit < 1 {
							limit = 100
						}
						if len(bucket.Families) > limit {
							bucket.Families = bucket.Families[len(bucket.Families)-limit:]
						}
						if e := write(tx, "repeated/bucket/"+id, bucket); e != nil {
							return e
						}
					}
					if e := indexStructure(tx, namespace, id, row.signature); e != nil {
						return e
					}
				}
			}
			if e := write(tx, "repeated/source_sequence", sequence); e != nil {
				return e
			}
			return write(tx, receipt, digest)
		})
	})
}
