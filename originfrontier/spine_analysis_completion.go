package originfrontier

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/message"
)

// AnalysisCompletionSupported prevents optional replay suppression on legacy or
// custom page backends that do not store completion receipts.
func (q *PagedQueue) AnalysisCompletionSupported() bool {
	if len(q.backends) == 0 {
		return false
	}
	for _, backend := range q.backends {
		if _, ok := backend.(*SpinePageBackend); !ok {
			return false
		}
	}
	return true
}

func (q *PagedQueue) AnalysisCompleted(ctx context.Context, c message.AnalysisCompletion) (bool, error) {
	if err := c.Validate(); err != nil {
		return false, err
	}
	if q.pageClosing.Load() {
		return false, ErrClosed
	}
	b, ok := q.backends[q.ownerIndex(site.Key(c.URI))].(*SpinePageBackend)
	if !ok {
		return false, errors.New("analysis completion requires a native owner")
	}
	return b.Store.AnalysisCompleted(ctx, c)
}
func (q *PagedQueue) CompleteAnalysis(ctx context.Context, c message.AnalysisCompletion) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if q.pageClosing.Load() {
		return ErrClosed
	}
	b, ok := q.backends[q.ownerIndex(site.Key(c.URI))].(*SpinePageBackend)
	if !ok {
		return errors.New("analysis completion requires a native owner")
	}
	if c.CompletedAt == 0 {
		c.CompletedAt = time.Now().UnixNano()
	}
	if p := q.options.Lifecycle; p != nil && p.DedupFor > 0 {
		c.ExpiresAt = lifecycleDeadline(c.CompletedAt, p.DedupFor)
	}
	return b.Store.CompleteAnalysis(ctx, c)
}

const analysisExpiryPrefix = "native/analysis-expiry/"

func completionExpiryKey(c message.AnalysisCompletion) []byte {
	return []byte(fmt.Sprintf("%s%016x/%s", analysisExpiryPrefix, c.ExpiresAt, c.Key))
}
func decodeCompletionExpiry(key, value []byte) (int64, string, error) {
	parts := strings.Split(strings.TrimPrefix(string(key), analysisExpiryPrefix), "/")
	if !strings.HasPrefix(string(key), analysisExpiryPrefix) || len(parts) != 2 {
		return 0, "", errors.New("invalid analysis expiry key")
	}
	at, e := strconv.ParseInt(parts[0], 16, 64)
	raw, h := hex.DecodeString(parts[1])
	if e != nil || at <= 0 || h != nil || len(raw) != 32 || hex.EncodeToString(raw) != parts[1] || string(value) != parts[1] || string(completionExpiryKey(message.AnalysisCompletion{ExpiresAt: at, Key: parts[1]})) != string(key) {
		return 0, "", errors.New("invalid analysis expiry record")
	}
	return at, parts[1], nil
}

func completionKey(c message.AnalysisCompletion) []byte {
	return spineEvidenceKey([]byte(message.AnalysisCompletionPrefix + c.Key))
}
func (s *SpineStore) AnalysisCompleted(ctx context.Context, c message.AnalysisCompletion) (found bool, err error) {
	if err = c.Validate(); err != nil {
		return
	}
	if err = ctx.Err(); err != nil {
		return
	}
	err = s.policy.GuardMany([]string{c.URI, c.EffectiveURI}, func() error {
		v, e := s.acquireSpineView(true)
		if e != nil {
			return e
		}
		defer v.reader.release()
		raw, closer, e := v.reader.Get(completionKey(c))
		if errors.Is(e, pebble.ErrNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		defer closer.Close()
		old, e := message.DecodeAnalysisCompletion(raw)
		if e != nil {
			return e
		}
		if old.Key != c.Key || old.Scope != c.Scope || old.URI != c.URI || old.EffectiveURI != c.EffectiveURI {
			return errors.New("analysis completion identity conflict")
		}
		found = old.CompletedAt > 0 && (old.ExpiresAt == 0 || old.ExpiresAt > s.clockNow().UnixNano())
		return nil
	})
	return
}
func (s *SpineStore) CompleteAnalysis(ctx context.Context, c message.AnalysisCompletion) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if c.CompletedAt == 0 {
		return errors.New("analysis completion time required")
	}
	if !s.buckets[readyBucket(site.Key(c.URI), 4096)] {
		return errors.New("foreign analysis completion")
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	for _, uri := range []string{c.URI, c.EffectiveURI} {
		if uri == "" {
			continue
		}
		if err = s.policy.Check(uri); err != nil {
			return err
		}
	}
	key := completionKey(c)
	fence := s.policy.WriteFence()
	return s.submit(ctx, spineRequest{nativeKey: string(key), nativeRows: 1, commitGuard: func(commit func() error) error {
		return s.policy.GuardMany([]string{c.URI, c.EffectiveURI}, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, b *pebble.Batch) error {
		previous, e := s.preparedURLValue(v, key)
		if e != nil {
			return e
		}
		if len(previous) > 0 {
			old, e := message.DecodeAnalysisCompletion(previous)
			if e != nil {
				return e
			}
			if old.Key != c.Key || old.Scope != c.Scope || old.URI != c.URI || old.EffectiveURI != c.EffectiveURI {
				return errors.New("analysis completion changed input")
			}
			if old.ExpiresAt == 0 || old.ExpiresAt > s.clockNow().UnixNano() {
				return errSpineAlreadyCommitted
			}
			if old.ExpiresAt > 0 {
				if e = preparedURLSet(v, b, spineEvidenceKey(completionExpiryKey(old)), nil); e != nil {
					return e
				}
			}
		}
		if e = s.requirePreparedFormat(v, b, 30); e != nil {
			return e
		}
		if c.ExpiresAt > 0 {
			if e = preparedURLSet(v, b, spineEvidenceKey(completionExpiryKey(c)), []byte(c.Key)); e != nil {
				return e
			}
		}
		return preparedURLSet(v, b, key, bytes.Clone(raw))
	}}).err
}

// Expiry is indexed independently of retained receipt history. Each pass reads
// at most 32 due index entries and deletes their receipts in one synchronous
// transaction. Expired proof never authorizes dropping a delivery.
func (s *SpineStore) retireAnalysisCompletions(ctx context.Context, after []byte, now time.Time) (next []byte, scanned int, err error) {
	v, err := s.acquireSpineView(true)
	if err != nil {
		return nil, 0, err
	}
	rows, err := (spineEvidenceReader{store: s, view: v}).Scan(ctx, []byte(analysisExpiryPrefix), after, 32)
	v.reader.release()
	if err != nil {
		return nil, 0, err
	}
	var due []codec.Record
	for _, row := range rows {
		at, _, e := decodeCompletionExpiry(row.Key, row.Value)
		if e != nil {
			return nil, 0, e
		}
		if at > now.UnixNano() {
			break
		}
		due = append(due, row)
		scanned++
		next = bytes.Clone(row.Key)
	}
	if len(due) < 32 {
		next = nil
	}
	if len(due) == 0 {
		return next, 0, nil
	}
	err = s.submit(ctx, spineRequest{nativeRows: len(due) * 2, apply: func(v *spineView, b *pebble.Batch) error {
		for _, row := range due {
			at, hash, e := decodeCompletionExpiry(row.Key, row.Value)
			if e != nil {
				return e
			}
			indexKey := spineEvidenceKey(row.Key)
			current, e := s.preparedURLValue(v, indexKey)
			if e != nil {
				return e
			}
			if len(current) == 0 {
				continue
			}
			if !bytes.Equal(current, row.Value) {
				return errors.New("analysis expiry changed identity")
			}
			key := spineEvidenceKey([]byte(message.AnalysisCompletionPrefix + hash))
			raw, e := s.preparedURLValue(v, key)
			if e != nil {
				return e
			}
			if len(raw) > 0 {
				c, e := message.DecodeAnalysisCompletion(raw)
				if e != nil {
					return e
				}
				if c.Key != hash {
					return errors.New("analysis expiry receipt identity conflict")
				}
				if c.ExpiresAt == at && at <= now.UnixNano() {
					if e = preparedURLSet(v, b, key, nil); e != nil {
						return e
					}
				}
			}
			if e = preparedURLSet(v, b, indexKey, nil); e != nil {
				return e
			}
		}
		return nil
	}}).err
	return
}
