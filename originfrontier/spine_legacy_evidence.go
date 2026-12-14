package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

// ImportLegacyDetectorRecord is an administrative capability, not a worker
// interface. The serialized migration keeps the target inactive until every
// source page has committed. Large windows are written in bounded chunks; the
// family head and replay receipt become visible together in the final chunk.
func (q *PagedQueue) ImportLegacyDetectorRecord(ctx context.Context, operation string, row frontier.ReplayDetectorRecord) error {
	if q.ReadyQueue == nil || q.options.Layout == nil {
		return errors.New("durable detector ownership required")
	}
	if q.pageClosing.Load() {
		return ErrClosed
	}
	if operation == "" || len(operation) > 256 || len(nativeMetadataURLs(operation)) > 0 {
		return errors.New("stable detector migration identity required")
	}
	if e := frontier.ValidateReplayDetectorRecord(row.Key, row.Value); e != nil {
		return e
	}
	var bucket int
	switch {
	case expandedTrapMetadata(row.Key):
		var err error
		bucket, err = trapMetadataBucket(row.Key)
		if err != nil {
			return err
		}
	case strings.HasPrefix(row.Key, message.AnalysisCompletionPrefix):
		c, err := message.DecodeAnalysisCompletion(row.Value)
		if err != nil {
			return err
		}
		bucket = readyBucket(site.Key(c.URI), 4096)
	case strings.HasPrefix(row.Key, "repeated/family/"):
		bucket = RepeatedFamilyBucket(strings.TrimPrefix(row.Key, "repeated/family/"))
	case strings.HasPrefix(row.Key, "trap/family/"):
		bucket = TrapFamilyBucket(strings.TrimPrefix(row.Key, "trap/family/"))
	case strings.HasPrefix(row.Key, "trap/gateway/"):
		bucket = TrapFamilyBucket(codec.GatewayOwnerID(strings.TrimPrefix(row.Key, "trap/gateway/")))
	case strings.HasPrefix(row.Key, "trap/gateway-member/"):
		parts := strings.Split(strings.TrimPrefix(row.Key, "trap/gateway-member/"), "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return errors.New("invalid gateway membership")
		}
		bucket = TrapFamilyBucket(codec.GatewayOwnerID(parts[1]))
	case strings.HasPrefix(row.Key, "repeated/site/"):
		canonical := strings.TrimPrefix(row.Key, "repeated/site/")
		if canonical == "" || site.Key(site.HTTPURL(canonical)) != canonical {
			return errors.New("invalid detector site")
		}
		bucket = readyBucket(canonical, 4096)
	case strings.HasPrefix(row.Key, "repeated/member/"):
		parts := strings.Split(strings.TrimPrefix(row.Key, "repeated/member/"), "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" || site.Key(site.HTTPURL(parts[1])) != parts[1] {
			return errors.New("invalid detector membership")
		}
		bucket = RepeatedFamilyBucket(parts[0])
	default:
		return errors.New("unsupported native detector import record")
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return e
	}
	s := sources[int(q.options.Layout.Owners[bucket])].Store
	if !s.buckets[bucket] {
		return ErrFenced
	}
	return s.importLegacyDetectorRecord(ctx, operation, row, q.options.RepeatedPages)
}

func (s *SpineStore) importLegacyDetectorRecord(ctx context.Context, operation string, row frontier.ReplayDetectorRecord, settings *repetition.Settings) error {
	// Own the caller's bytes before preparing or waiting on a shard.
	row.Value = bytes.Clone(row.Value)
	receiptKey := spineEvidenceKey([]byte(fmt.Sprintf("native/legacy-import/%x", sha256.Sum256([]byte(operation+"\x00"+row.Key)))))
	digest := fmt.Sprintf("%x", sha256.Sum256(row.Value))
	view, e := s.acquireSpineView(true)
	if e != nil {
		return e
	}
	reader := spineEvidenceReader{store: s, view: view}
	prior, e := s.preparedURLValue(view, receiptKey)
	if e != nil {
		view.reader.release()
		return e
	}
	if len(prior) > 0 {
		view.reader.release()
		if string(prior) != digest {
			return errors.New("detector migration replay changed payload")
		}
		return ctx.Err()
	}
	var rows []codec.Mutation
	switch {
	case expandedTrapMetadata(row.Key):
		rows = []codec.Mutation{{Record: codec.Record{Key: []byte(row.Key), Value: bytes.Clone(row.Value)}}}
	case strings.HasPrefix(row.Key, "repeated/family/"):
		rows, e = codec.PrepareLegacyRepeatedFamily(ctx, reader, operation, row)
	case strings.HasPrefix(row.Key, "trap/family/"):
		rows, e = codec.PrepareLegacyTrapFamily(ctx, row)
	case strings.HasPrefix(row.Key, message.AnalysisCompletionPrefix):
		c, err := message.DecodeAnalysisCompletion(row.Value)
		if err != nil {
			e = err
			break
		}
		rows = []codec.Mutation{{Record: codec.Record{Key: []byte(row.Key), Value: bytes.Clone(row.Value)}}}
		if c.ExpiresAt > 0 {
			rows = append(rows, codec.Mutation{Record: codec.Record{Key: completionExpiryKey(c), Value: []byte(c.Key)}})
		}
	case strings.HasPrefix(row.Key, "trap/gateway/"), strings.HasPrefix(row.Key, "trap/gateway-member/"):
		rows = []codec.Mutation{{Record: codec.Record{Key: []byte(row.Key), Value: bytes.Clone(row.Value)}}}
	case strings.HasPrefix(row.Key, "repeated/site/"):
		var record codec.Record
		record, e = codec.LegacyRepeatedSite(row)
		if e == nil {
			var state repetition.SiteState
			e = json.Unmarshal(record.Value, &state)
			if e == nil {
				configured := repetition.Default()
				if settings != nil {
					configured = *settings
				}
				routing := frontier.BuildHostRouting(state.Window, state.Site, state.Epoch, configured)
				raw, err := json.Marshal(routing)
				e = err
				rows = []codec.Mutation{{Record: record}, {Record: codec.Record{Key: []byte("native/repeated-host-routing/" + state.Site), Value: raw}}}
			}
		}
	case strings.HasPrefix(row.Key, "repeated/member/"):
		parts := strings.Split(strings.TrimPrefix(row.Key, "repeated/member/"), "/")
		var family repetition.FamilyState
		family, e = codec.ReadRepeatedOwnerState(ctx, reader, parts[0])
		if e == nil {
			raw, err := json.Marshal(family.Epoch)
			e = err
			rows = []codec.Mutation{{Record: codec.Record{Key: []byte(row.Key), Value: raw}}}
		}
	}
	// Pin the preexisting family/site generation. A live writer cannot be
	// overwritten by an administrative conversion prepared against older state.
	var anchor []byte
	if strings.HasPrefix(row.Key, "repeated/family/") || strings.HasPrefix(row.Key, "trap/family/") {
		anchor = []byte(fmt.Sprintf("family/%x/head", sha256.Sum256([]byte(row.Key))))
	} else {
		anchor = []byte(row.Key)
	}
	previous, anchorErr := reader.Get(ctx, anchor)
	if errors.Is(anchorErr, codec.ErrNotFound) {
		previous = nil
		anchorErr = nil
	}
	view.reader.release()
	if e != nil {
		return e
	}
	if anchorErr != nil {
		return anchorErr
	}
	refs, e := codec.CompactMutationWriteReferences(rows)
	if e != nil {
		return e
	}
	fence := s.policy.WriteFence()
	// Write immutable parts and membership first. Activation contains only the
	// header/directory/mode/index plus the authoritative import receipt.
	var parts, activation []codec.Mutation
	for _, r := range rows {
		key := string(r.Key)
		if bytes.Equal(r.Key, anchor) || strings.HasPrefix(key, "family/") || strings.HasPrefix(key, "native/family-directory/") || strings.HasPrefix(key, "native/repeated-event-mode/") || strings.HasPrefix(key, "native/repeated-event-band/") || strings.HasPrefix(key, "native/trap-owner-mode/") || strings.HasPrefix(key, "trap/band/") {
			activation = append(activation, r)
		} else {
			parts = append(parts, r)
		}
	}
	if len(activation) > 127 {
		return errors.New("detector activation exceeds transaction budget")
	}
	commit := func(changes []codec.Mutation, final bool) error {
		if len(changes) > 128 {
			return errors.New("detector import transaction exceeds record budget")
		}
		size := 0
		for _, r := range changes {
			size += len(r.Key) + len(r.Value)
		}
		if size > maximumPageEventBytes-(32<<10) {
			return errors.New("detector import exceeds byte budget")
		}
		return s.submit(ctx, spineRequest{nativeRows: 128, nativeWork: 1, commitGuard: func(write func() error) error {
			return s.policy.GuardMany(refs, func() error {
				if e := fence(); e != nil {
					return e
				}
				return write()
			})
		}, apply: func(v *spineView, b *pebble.Batch) error {
			seen, e := s.preparedURLValue(v, receiptKey)
			if e != nil {
				return e
			}
			if len(seen) > 0 {
				if string(seen) != digest {
					return errors.New("detector migration replay changed payload")
				}
				return errSpineAlreadyCommitted
			}
			current, e := s.preparedURLValue(v, spineEvidenceKey(anchor))
			if e != nil {
				return e
			}
			if !bytes.Equal(current, previous) {
				return errors.New("detector changed during migration preparation")
			}
			if e = s.checkCompactFamilyCleanup(v, changes); e != nil {
				return e
			}
			for _, r := range changes {
				raw := r.Value
				if r.Delete {
					raw = nil
				}
				if e = preparedURLSet(v, b, spineEvidenceKey(r.Key), raw); e != nil {
					return e
				}
				if strings.HasPrefix(string(r.Key), "trap/survey-delivery/") && !r.Delete {
					v.SurveyReceipts = true
				}
				if strings.HasPrefix(string(r.Key), "trap/pattern-hold/") || strings.HasPrefix(string(r.Key), "trap/survey-hold/") {
					var h patternHold
					if e = json.Unmarshal(raw, &h); e != nil {
						return e
					}
					if h.Survey {
						*v = setSurveyPatternHeld(*v, h.Origin, h.Pattern, h.Epoch == v.SurveyEpoch)
						v.SurveyHolds, _, _ = v.SurveyHolds.Insert(patternHoldKey(h.Origin, h.Pattern), h)
					} else {
						*v = setPatternHeld(*v, h.Origin, h.Pattern, true)
					}
				}
			}
			if final {
				if e = preparedURLSet(v, b, receiptKey, []byte(digest)); e != nil {
					return e
				}
			}
			version := 29
			if expandedTrapMetadata(row.Key) {
				version = 31
			}
			if strings.HasPrefix(row.Key, message.AnalysisCompletionPrefix) {
				version = 30
			}
			return s.requirePreparedFormat(v, b, version)
		}}).err
	}
	for n := 0; n < len(parts); n += 128 {
		if e = commit(parts[n:min(n+128, len(parts))], false); e != nil {
			return e
		}
	}
	return commit(activation, true)
}
