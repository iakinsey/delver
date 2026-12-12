package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/dgraph-io/badger/v3/options"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
)

type ReplayMetadataAudit struct {
	Dataset             string           `json:"dataset"`
	Complete            bool             `json:"complete"`
	Records             int64            `json:"records"`
	StoredBytes         int64            `json:"stored_bytes"`
	Namespaces          map[string]int64 `json:"namespaces"`
	SHA256              string           `json:"logical_sha256"`
	Policy              string           `json:"policy,omitempty"`
	BlockedRecords      int64            `json:"blocked_records,omitempty"`
	BlockedNamespaces   map[string]int64 `json:"blocked_namespaces,omitempty"`
	ProtectionKeySchema int              `json:"protection_key_schema,omitempty"`
}

// AuditReplayMetadata is read-only and streams current records. It checks
// block/value checksums and rejects bodies or unknown schemas before a replay
// workload may open the captured state.
func AuditReplayMetadata(ctx context.Context, path, dataset string, progress func(int64), policies ...protection.RecoveryPolicy) (result ReplayMetadataAudit, err error) {
	result = ReplayMetadataAudit{Dataset: dataset, Namespaces: map[string]int64{}}
	if len(policies) > 1 {
		return result, fmt.Errorf("at most one replay protection policy is supported")
	}
	var match func(string) bool
	if len(policies) == 1 {
		if err = policies[0].Validate(); err != nil {
			return result, err
		}
		result.Policy = policies[0].Digest
		result.ProtectionKeySchema = 2
		result.BlockedNamespaces = map[string]int64{}
		match = protection.NewMatcher(policies[0].Entries, policies[0].Targets).Matches
	}
	if dataset != "frontier" && dataset != "requests" && dataset != "source_progress" {
		return result, fmt.Errorf("unsupported replay dataset")
	}
	if _, err = os.Stat(filepath.Join(path, "MANIFEST")); err != nil {
		return result, err
	}
	log := &textAuditLogger{}
	db, err := badger.Open(badger.DefaultOptions(path).WithLogger(log).WithReadOnly(true).WithBlockCacheSize(32 << 20).WithIndexCacheSize(16 << 20).WithChecksumVerificationMode(options.OnBlockRead).WithVerifyValueChecksum(true))
	if err != nil {
		return result, err
	}
	defer func() {
		if e := db.Close(); err == nil {
			err = e
		}
	}()
	digest := sha256.New()
	err = visitReplayMetadata(ctx, db, dataset, func(key string, raw, decoded []byte, expires uint64) error {
		if decoded != nil {
			if e := inspectTextMetadata(decoded, nil); e != nil {
				return e
			}
		}
		replayDigest(digest, []byte(key), raw, expires)
		result.Records++
		result.StoredBytes += int64(len(key) + len(raw))
		namespace, _, _ := strings.Cut(key, "/")
		if dataset != "frontier" {
			namespace, _, _ = strings.Cut(key, "\x00")
		}
		if dataset == "requests" && strings.Contains(namespace, ":") {
			namespace = "records"
		}
		// Queue primary keys begin with the crawl ID rather than a namespace.
		if dataset == "requests" && namespace != "pending" && namespace != "active" && namespace != "active_ready" && namespace != "count" && namespace != "outputs" {
			namespace = "records"
		}
		result.Namespaces[namespace]++
		if match != nil {
			blocked := protection.References(key, match)
			if dataset == "frontier" {
				blocked = replayKeyMatches(key, match)
			}
			if !blocked && decoded != nil {
				_, changed, e := protection.SanitizeJSON(decoded, match)
				if e != nil {
					return e
				}
				blocked = changed
			}
			if blocked {
				result.BlockedRecords++
				result.BlockedNamespaces[namespace]++
			}
		}
		if progress != nil && result.Records%128 == 0 {
			progress(result.Records)
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	if err = log.check(); err != nil {
		return result, err
	}
	result.SHA256 = hex.EncodeToString(digest.Sum(nil))
	result.Complete = true
	return result, nil
}

// Match the ordinary frontier verifier's distinction between index-site
// components and a URL's path. A hostname-looking path is not a host index.
func replayKeyMatches(key string, match func(string) bool) bool {
	prefix := key
	if separator := strings.Index(key, "://"); separator >= 0 {
		start := strings.LastIndexByte(key[:separator], '/') + 1
		scheme := key[start:separator]
		if strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https") {
			if match(key[start:]) {
				return true
			}
			prefix = key[:start]
		}
	}
	for _, part := range strings.Split(prefix, "/") {
		if (strings.Contains(part, ".") || net.ParseIP(part) != nil) && match(site.HTTPURL(part)) {
			return true
		}
	}
	return protection.References(key, match)
}
