package frontier

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

type DetectorNamespaceAudit struct {
	Records, DecodedBytes, Blocked int64
	LogicalSHA256                  string
}
type DetectorAudit struct {
	ReadOnly       bool
	Policy         string
	ElapsedSeconds float64
	Namespaces     map[string]DetectorNamespaceAudit
}

// AuditOfflineDetectors acquires Badger's ordinary read-only shared lock on a
// settled source. It cannot initialize a Store or modify scheduling/cleanup.
// Only typed metadata namespaces are examined; bodies and n-grams are excluded.
func AuditOfflineDetectors(ctx context.Context, path string, policy protection.RecoveryPolicy) (DetectorAudit, error) {
	out := DetectorAudit{ReadOnly: true, Policy: policy.Digest, Namespaces: map[string]DetectorNamespaceAudit{}}
	if path == "" {
		return out, errors.New("settled detector source required")
	}
	if e := ctx.Err(); e != nil {
		return out, e
	}
	if _, e := os.Stat(filepath.Join(path, "MANIFEST")); e != nil {
		return out, e
	}
	if e := policy.Validate(); e != nil {
		return out, e
	}
	db, e := badger.Open(frontierOptions(path, 32).WithReadOnly(true).WithLogger(nil))
	if e != nil {
		return out, e
	}
	defer db.Close()
	matcher := protection.NewMatcher(policy.Entries, policy.Targets)
	match := func(s string) bool { return matcher.Matches(s) || matcher.MatchesDomain(s) }
	started := time.Now()
	e = db.View(func(tx *badger.Txn) error {
		for _, prefix := range replayDetectorPrefixes {
			count := DetectorNamespaceAudit{}
			digest := sha256.New()
			opts := badger.DefaultIteratorOptions
			opts.Prefix = []byte(prefix)
			opts.PrefetchValues = false
			it := tx.NewIterator(opts)
			err := func() error {
				defer it.Close()
				for it.Seek([]byte(prefix)); it.ValidForPrefix(opts.Prefix); it.Next() {
					if e := ctx.Err(); e != nil {
						return e
					}
					item := it.Item()
					key := string(item.KeyCopy(nil))
					var raw []byte
					if e := item.Value(func(value []byte) error { var e error; raw, e = replayDecodedCopy(key, value); return e }); e != nil {
						return e
					}
					if len(raw) > maxFamilyDecoded {
						return errors.New("detector audit exceeds existing decode bound")
					}
					if e := ValidateReplayDetectorRecord(key, raw); e != nil {
						return errors.New("invalid declared detector metadata schema")
					}
					blocked := false
					for _, part := range strings.Split(key, "/") {
						if match(site.HTTPURL(part)) {
							blocked = true
							break
						}
					}
					_, changed, e := protection.SanitizeJSON(raw, match)
					if e != nil {
						return errors.New("invalid detector metadata references")
					}
					count.Records++
					count.DecodedBytes += int64(len(raw))
					if blocked || changed {
						count.Blocked++
					}
					var size [8]byte
					binary.BigEndian.PutUint64(size[:], uint64(len(key)))
					digest.Write(size[:])
					digest.Write([]byte(key))
					binary.BigEndian.PutUint64(size[:], uint64(len(raw)))
					digest.Write(size[:])
					digest.Write(raw)
				}
				return nil
			}()
			if err != nil {
				return err
			}
			count.LogicalSHA256 = hex.EncodeToString(digest.Sum(nil))
			out.Namespaces[prefix] = count
		}
		return nil
	})
	out.ElapsedSeconds = time.Since(started).Seconds()
	return out, e
}
