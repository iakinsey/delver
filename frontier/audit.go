package frontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/types/message"
	"hash"
	"io"
	"strings"
)

type AuditNamespace struct {
	LiveKeys                int64 `json:"live_keys"`
	LiveKeyBytes            int64 `json:"live_key_bytes"`
	LiveValueBytes          int64 `json:"live_value_bytes"`
	RetainedVersions        int64 `json:"retained_versions"`
	RetainedVersionBytes    int64 `json:"retained_version_bytes"`
	ReferencedValueLogBytes int64 `json:"referenced_value_log_bytes"`
}
type AuditSummary struct {
	Format        int                       `json:"format"`
	Kind          string                    `json:"kind"`
	ReadTimestamp uint64                    `json:"read_timestamp"`
	Namespaces    map[string]AuditNamespace `json:"namespaces"`
	LogicalSHA256 string                    `json:"logical_sha256"`
	LiveKeys      int64                     `json:"live_keys"`
	StagedRecords int64                     `json:"staged_records"`
	Complete      bool                      `json:"complete"`
}
type AuditDiscovery struct {
	Kind           string `json:"kind"`
	URI            string `json:"uri_hash"`
	Payload        string `json:"payload_hash"`
	Origin         string `json:"origin_hash"`
	Receipt        string `json:"receipt_hash"`
	Replay         string `json:"replay_hash"`
	Depth          int    `json:"depth"`
	Hops           int    `json:"hops"`
	Attempt        int    `json:"attempt"`
	Normal         bool   `json:"normal"`
	CandidateState string `json:"candidate_state"`
	Better         bool   `json:"better_path"`
}

func auditHash(b []byte) string { x := sha256.Sum256(b); return hex.EncodeToString(x[:]) }
func auditNamespace(key string) string {
	parts := strings.SplitN(key, "/", 3)
	if len(parts) > 1 && (parts[0] == "repeated" || parts[0] == "trap") {
		return parts[0] + "/" + parts[1]
	}
	return parts[0]
}
func digestPart(h hash.Hash, b []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(b)))
	h.Write(length[:])
	h.Write(b)
}

// Audit streams a single Badger read snapshot through the owning Store. It has
// constant keyspace memory and emits only hashes, routing fields and aggregate
// measurements. A complete final summary is mandatory for consumers.
func (s *Store) Audit(ctx context.Context, out io.Writer, progress func(int64)) (AuditSummary, error) {
	summary := AuditSummary{Format: 1, Kind: "summary", Namespaces: map[string]AuditNamespace{}}
	encoder := json.NewEncoder(out)
	digest := sha256.New()
	err := s.db.View(func(tx *badger.Txn) error {
		summary.ReadTimestamp = tx.ReadTs()
		if e := encoder.Encode(map[string]interface{}{"format": 1, "kind": "header", "read_timestamp": tx.ReadTs()}); e != nil {
			return e
		}
		opts := badger.DefaultIteratorOptions
		opts.AllVersions = true
		opts.PrefetchValues = false
		it := tx.NewIterator(opts)
		defer it.Close()
		var previous []byte
		var classifier *repeatedClassifier
		for it.Rewind(); it.Valid(); it.Next() {
			if e := ctx.Err(); e != nil {
				return e
			}
			item := it.Item()
			key := item.Key()
			ns := auditNamespace(string(key))
			n := summary.Namespaces[ns]
			latest := !bytes.Equal(key, previous)
			if latest {
				previous = append(previous[:0], key...)
			} else {
				n.RetainedVersions++
				n.RetainedVersionBytes += item.EstimatedSize()
				summary.Namespaces[ns] = n
				continue
			}
			if item.IsDeletedOrExpired() {
				summary.Namespaces[ns] = n
				continue
			}
			n.LiveKeys++
			n.LiveKeyBytes += int64(len(key))
			summary.LiveKeys++
			// In pinned Badger v3, an out-of-line item's EstimatedSize is the exact
			// value-pointer length; inline entries equal KeySize+ValueSize.
			if item.EstimatedSize() > item.KeySize()+item.ValueSize() {
				n.ReferencedValueLogBytes += item.EstimatedSize()
			}
			e := item.Value(func(raw []byte) error {
				n.LiveValueBytes += int64(len(raw))
				digestPart(digest, key)
				digestPart(digest, raw)
				var expiry [8]byte
				binary.BigEndian.PutUint64(expiry[:], item.ExpiresAt())
				digest.Write(expiry[:])
				digest.Write([]byte{item.UserMeta()})
				if strings.HasPrefix(string(key), "staged/") || strings.HasPrefix(string(key), "trap/staged/") {
					var req message.FetcherRequest
					if e := json.Unmarshal(raw, &req); e != nil {
						return e
					}
					uri, e := Normalize(req.URI, "")
					if e != nil {
						return e
					}
					req.URI = uri
					origin := req.Origin
					if origin != "" {
						if normalized, e := Normalize(origin, ""); e == nil {
							origin = normalized
						}
					}
					originalKey := string(key)
					if strings.HasPrefix(originalKey, "trap/staged/") {
						originalKey, e = parkedDiscoveryKey(originalKey)
						if e != nil {
							return e
						}
					}
					marker, _, e := chunkMarker(originalKey)
					if e != nil {
						return e
					}
					if classifier == nil || summary.StagedRecords%128 == 0 {
						classifier = newRepeatedClassifier(s, tx)
					}
					repeated, e := s.candidateRepeated(tx, Candidate{Request: req}, classifier)
					if e != nil {
						return e
					}
					row := AuditDiscovery{Kind: "staged", URI: auditHash([]byte(uri)), Payload: auditHash(raw), Origin: auditHash([]byte(origin)), Receipt: auditHash([]byte(marker)), Replay: auditHash([]byte(string(req.RequestID) + "\x00" + string(req.FrontierGeneration))), Depth: req.Depth, Hops: req.Hops, Attempt: req.Attempt, Normal: !repeated}
					var c Candidate
					if e = s.readCandidate(tx, uri, &c); e == nil {
						row.CandidateState = c.State
						row.Better = req.BetterTraversalThan(c.Request)
					} else if e != badger.ErrKeyNotFound {
						return e
					}
					if e = encoder.Encode(row); e != nil {
						return e
					}
					summary.StagedRecords++
				}
				return nil
			})
			if e != nil {
				return e
			}
			summary.Namespaces[ns] = n
			if progress != nil && summary.LiveKeys%10000 == 0 {
				progress(summary.LiveKeys)
			}
		}
		return nil
	})
	if err != nil {
		return summary, err
	}
	summary.Complete = true
	summary.LogicalSHA256 = hex.EncodeToString(digest.Sum(nil))
	if e := encoder.Encode(summary); e != nil {
		return summary, e
	}
	return summary, nil
}
