package frontier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/message"
	"io"
	"net"
	"sort"
	"strings"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/protection"
)

// ReplayDetectorRecord contains only existing detector metadata. Bodies, text,
// n-grams, headers, credentials, URL lifecycle and staging are never exported.
type ReplayDetectorRecord struct {
	Key              string          `json:"key"`
	Value            json.RawMessage `json:"value"`
	ExpiresAt        uint64          `json:"expires_at,omitempty"`
	InvalidatedSites []string        `json:"invalidated_sites,omitempty"`
	InvalidatedHosts []string        `json:"invalidated_hosts,omitempty"`
}
type ReplayDetectorPage struct {
	After       string
	Complete    bool
	Records     int
	Invalidated int
}

var replayDetectorPrefixes = []string{
	message.AnalysisCompletionPrefix,
	"trap/allow/", "trap/blocked/", "trap/family/", "trap/band/", "trap/gateway/", "trap/gateway-member/", "trap/evidence-receipt/", "trap/projection-receipt/",
	"repeated/band/", "repeated/bucket/", "repeated/family/", "repeated/site/", "repeated/page/", "repeated/source/", "repeated/member/", "repeated/coverage/", "repeated/projection/",
	"trap/pattern/", "trap/pattern-hold/", "trap/survey/", "trap/survey-delivery/", "trap/survey-hold/", "native/trap-owner-receipt/pattern/",
}

// ReplayDetectorRecords is an owner-controlled, bounded conversion primitive
// for an immutable, verified capture. The caller must keep that capture settled
// across pages; this is not a consistent live export protocol. Current policy
// rejection aborts instead of silently omitting related evidence or receipts.
func (s *Store) ReplayDetectorRecords(ctx context.Context, after string, limit int, match func(string) bool, visit func(ReplayDetectorRecord) error) (out ReplayDetectorPage, err error) {
	return s.replayDetectorRecords(ctx, after, limit, match, visit, false)
}

func (s *Store) replayDetectorRecords(ctx context.Context, after string, limit int, match func(string) bool, visit func(ReplayDetectorRecord) error, migration bool) (out ReplayDetectorPage, err error) {
	if match == nil || visit == nil || limit < 1 || limit > 128 {
		return out, errors.New("current policy, visitor and limit 1–128 required")
	}
	out.After = after
	prefixes := append([]string(nil), replayDetectorPrefixes...)
	if migration {
		prefixes = []string{"repeated/family/", "repeated/member/", "repeated/site/", "trap/family/", "trap/gateway/", "trap/gateway-member/", message.AnalysisCompletionPrefix}
		prefixes = append(prefixes, "trap/pattern/", "trap/pattern-hold/", "trap/survey/", "trap/survey-delivery/", "trap/survey-hold/", "native/trap-owner-receipt/pattern/")
	}
	sort.Strings(prefixes)
	err = s.view(func(tx *badger.Txn) error {
		familyInvalid := map[string]bool{}
		for _, prefix := range prefixes {
			// All keys under this prefix precede a cursor outside and above it.
			if after > prefix && !strings.HasPrefix(after, prefix) {
				continue
			}
			options := badger.DefaultIteratorOptions
			options.Prefix = []byte(prefix)
			options.PrefetchValues = false
			it := tx.NewIterator(options)
			start := []byte(prefix)
			if strings.HasPrefix(after, prefix) {
				start = append([]byte(after), 0)
			}
			for it.Seek(start); it.ValidForPrefix(options.Prefix); it.Next() {
				if e := ctx.Err(); e != nil {
					it.Close()
					return e
				}
				if out.Records == limit {
					it.Close()
					return nil
				}
				item := it.Item()
				key := string(item.KeyCopy(nil))
				blockedKey := false
				for _, part := range strings.Split(key, "/") {
					if (strings.Contains(part, ".") || net.ParseIP(part) != nil) && match(site.HTTPURL(part)) {
						blockedKey = true
					}
				}
				if blockedKey {
					if !migration {
						it.Close()
						return protection.ErrBlocked
					}
					out.After, out.Records, out.Invalidated = key, out.Records+1, out.Invalidated+1
					continue
				}
				var raw []byte
				e := item.Value(func(value []byte) error {
					var e error
					raw, e = replayDecodedCopy(key, value)
					return e
				})
				if e == nil && len(raw) > maxFamilyDecoded {
					e = errors.New("detector record exceeds existing decoding bound")
				}
				if e == nil {
					e = ValidateReplayDetectorRecord(key, raw)
				}
				invalidated := false
				if e == nil {
					_, changed, check := protection.SanitizeJSON(raw, match)
					e = check
					if e == nil && changed {
						if migration {
							invalidated = true
						} else {
							e = protection.ErrBlocked
						}
					}
				}
				if e == nil && migration && !invalidated {
					invalidated, e = detectorMigrationDependencyInvalid(tx, key, raw, match, familyInvalid)
				}
				var invalidSites, invalidHosts []string
				if invalidated {
					invalidSites, invalidHosts, e = detectorMigrationInvalidationReferences(key, raw, match)
					// Empty values are explicit derived-state invalidations. Never
					// export the rejected evidence or forge replacement measurements.
					raw = nil
					out.Invalidated++
				}
				if e == nil {
					e = visit(ReplayDetectorRecord{Key: key, Value: json.RawMessage(raw), ExpiresAt: item.ExpiresAt(), InvalidatedSites: invalidSites, InvalidatedHosts: invalidHosts})
				}
				if e != nil {
					it.Close()
					return e
				}
				out.After = key
				out.Records++
			}
			it.Close()
		}
		out.Complete = true
		return nil
	})
	return
}

// Decode against the retained model before exporting bytes. An unknown record
// version or undeclared payload field is an error, never a plaintext escape
// through an otherwise allowed namespace.
// ValidateReplayDetectorRecord rejects undeclared fields before offline conversion.
func ValidateReplayDetectorRecord(key string, raw []byte) error {
	if strings.HasPrefix(key, message.AnalysisCompletionPrefix) {
		c, e := message.DecodeAnalysisCompletion(raw)
		if e != nil {
			return e
		}
		if c.CompletedAt == 0 || key != message.AnalysisCompletionPrefix+c.Key {
			return errors.New("invalid completion restore identity")
		}
		return nil
	}
	var target interface{}
	switch {
	case strings.HasPrefix(key, "trap/pattern/"):
		target = &trap.Finding{}
	case strings.HasPrefix(key, "trap/pattern-hold/"), strings.HasPrefix(key, "trap/survey-hold/"):
		target = &trap.PatternHold{}
	case strings.HasPrefix(key, "trap/survey/"):
		target = &trap.SurveyScope{}
	case strings.HasPrefix(key, "trap/survey-delivery/"):
		target = &trap.SurveyDelivery{}
	case strings.HasPrefix(key, "native/trap-owner-receipt/pattern/"):
		target = &struct {
			URI string `json:"uri"`
			At  int64  `json:"at"`
		}{}
	case strings.HasPrefix(key, "trap/family/"):
		target = &TrapFamily{}
	case strings.HasPrefix(key, "trap/blocked/"):
		target = &TrapDecision{}
	case strings.HasPrefix(key, "trap/gateway/"):
		target = &GatewayCluster{}
	case strings.HasPrefix(key, "trap/evidence-receipt/"):
		target = &evidenceReceipt{}
	case strings.HasPrefix(key, "trap/projection-receipt/"):
		target = &struct {
			Digest string `json:"digest"`
		}{}
	case strings.HasPrefix(key, "repeated/family/"):
		target = &repeatedFamily{}
	case strings.HasPrefix(key, "repeated/bucket/"):
		target = &repeatedBucket{}
	case strings.HasPrefix(key, "repeated/site/"):
		target = &repeatedSite{}
	case strings.HasPrefix(key, "repeated/page/"), strings.HasPrefix(key, "repeated/source/"):
		target = &repeatedPage{}
	case strings.HasPrefix(key, "repeated/projection/"):
		target = &repetition.Update{}
	case strings.HasPrefix(key, "repeated/member/"), strings.HasPrefix(key, "repeated/coverage/"):
		target = new(int64)
	case strings.HasPrefix(key, "trap/allow/"), strings.HasPrefix(key, "trap/band/"), strings.HasPrefix(key, "trap/gateway-member/"), strings.HasPrefix(key, "repeated/band/"):
		target = new(bool)
	default:
		return errors.New("unsupported detector record schema")
	}
	if strings.HasPrefix(key, "repeated/family/") {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		if profile, ok := fields["prototype"]; ok {
			// Profile has a compatibility UnmarshalJSON method. Decoder-level unknown
			// field rejection does not reach inside that method, so check its wire
			// keys explicitly before the typed fingerprint decoder runs.
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(profile, &keys); err != nil {
				return err
			}
			allowed := map[string]bool{"requested_uri": true, "uri": true, "site": true, "event": true, "timestamp": true, "queued_at": true, "structure": true, "text": true, "destinations": true, "destination_set": true}
			for name := range keys {
				if !allowed[name] {
					return errors.New("undeclared repeated profile field")
				}
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return fmt.Errorf("unsupported detector record schema: %w", err)
	}
	if strings.HasPrefix(key, "trap/projection-receipt/") {
		if err := validateProjectionReceipt(raw); err != nil {
			return err
		}
	}
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		namespace := strings.Join(strings.Split(key, "/")[:2], "/")
		return fmt.Errorf("trailing detector record data: namespace=%s bytes=%d offset=%d decode=%T", namespace, len(raw), dec.InputOffset(), err)
	}
	return nil
}

// Uncompressed decodeStored results can alias Badger's callback-scoped bytes.
// Exported records own their storage before a visitor retains them or performs
// another database read/write that could reuse an internal decode buffer.
func replayDecodedCopy(key string, value []byte) ([]byte, error) {
	decoded, err := decodeStored(key, value)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), decoded...), nil
}
