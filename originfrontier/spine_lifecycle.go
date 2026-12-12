package originfrontier

// Scheduling retention is separate from permanent report accounting. The same
// shard owner commits terminal metadata and time-ordered maintenance indexes.
import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
)

type LifecyclePolicy struct {
	CleanupInterval  time.Duration `json:"cleanup_interval,omitempty"`
	CleanupBatchSize int           `json:"cleanup_batch_size,omitempty"`
	CompletedFor     time.Duration `json:"completed_for"`
	FailedFor        time.Duration `json:"failed_for"`
	DedupFor         time.Duration `json:"dedup_for"`
	RevisitAfter     time.Duration `json:"revisit_after"`
}

func (p LifecyclePolicy) Validate() error {
	if p.CleanupInterval < 0 || p.CleanupBatchSize < 0 {
		return errors.New("cleanup interval and batch size must be nonnegative")
	}
	for _, d := range []time.Duration{p.CompletedFor, p.FailedFor, p.DedupFor, p.RevisitAfter} {
		if d < 0 {
			return errors.New("lifecycle durations must be nonnegative")
		}
	}
	if p.DedupFor != 0 && (p.CompletedFor == 0 || p.FailedFor == 0 || p.DedupFor < p.CompletedFor || p.DedupFor < p.FailedFor) {
		return errors.New("dedup retention must cover detail retention")
	}
	return nil
}

func (p LifecyclePolicy) cleanupSettings() (time.Duration, int) {
	interval, batch := p.CleanupInterval, p.CleanupBatchSize
	if interval == 0 {
		interval = 5 * time.Minute
	}
	if batch == 0 {
		batch = 1000
	}
	return interval, batch
}

type terminalWorkState struct {
	FutureOnly         bool    `json:"future_only,omitempty"`
	ImportedRevisitDue int64   `json:"imported_revisit_due,omitempty"`
	ImportedOrigins    []int64 `json:"imported_origins,omitempty"`
	RetentionFrom      int64   `json:"retention_from,omitempty"`
	QueuedAt           int64   `json:"queued_at,omitempty"`
	Version            int     `json:"version"`
	Identity           string  `json:"identity"`
	Digest             string  `json:"digest"`
	Work               Work    `json:"work"`
	CompletedAt        int64   `json:"completed_at"`
	Failed             bool    `json:"failed,omitempty"`
	Excluded           bool    `json:"excluded,omitempty"`
	DetailsExpired     bool    `json:"details_expired,omitempty"`
	DedupExpired       bool    `json:"dedup_expired,omitempty"`
	DetailsUntil       int64   `json:"details_until,omitempty"`
	DedupUntil         int64   `json:"dedup_until,omitempty"`
	RevisitAt          int64   `json:"revisit_at,omitempty"`
}

func lifecycleRecordKey(uri string) []byte {
	digest := sha256.Sum256([]byte(uri))
	return append([]byte("lifecycle/terminal/"), digest[:]...)
}
func lifecycleIndexKey(kind byte, deadline int64, uri string) []byte {
	prefix := append([]byte("lifecycle/index/"), kind, '/')
	key := make([]byte, len(prefix)+8+sha256.Size)
	copy(key, prefix)
	binary.BigEndian.PutUint64(key[len(prefix):], uint64(deadline))
	digest := sha256.Sum256([]byte(uri))
	copy(key[len(prefix)+8:], digest[:])
	return key
}
func lifecycleDeadline(at int64, life time.Duration) int64 {
	if life == 0 {
		return 0
	}
	if int64(life) > math.MaxInt64-at {
		return math.MaxInt64
	}
	return at + int64(life)
}

// Fetch timestamps have whole-second precision. A queued timestamp inside
// that precision window supplies an existing lower bound; arbitrary future
// queued values must not move an observation into a later second.
func lifecycleQueuedLowerBound(at, queued int64) int64 {
	if at > 0 && queued > at && queued-at < int64(time.Second) {
		return queued
	}
	return at
}

func terminalIndexDeadlines(row terminalWorkState) map[byte]int64 {
	return map[byte]int64{'d': row.DetailsUntil, 'u': row.DedupUntil, 'r': row.RevisitAt}
}

// Preparation is reusable inside an analysis/completion transaction. It keeps
// old delivery replay and older history from moving a deadline forward.
func (s *SpineStore) prepareTerminalState(view *spineView, batch *pebble.Batch, id string, work Work, at int64, failed, excluded bool, policy LifecyclePolicy, anchor int64) error {
	encodedInput, err := json.Marshal(struct {
		Work     Work
		Failed   bool
		Excluded bool
	}{work, failed, excluded})
	if err != nil {
		return err
	}
	inputHash := sha256.Sum256(encodedInput)
	digest := hex.EncodeToString(inputHash[:])
	key := lifecycleRecordKey(work.URL)
	raw, err := s.preparedURLValue(view, key)
	if err != nil {
		return err
	}
	if len(raw) > 0 {
		var old terminalWorkState
		if err = json.Unmarshal(raw, &old); err != nil {
			return err
		}
		if old.Version != 1 || old.Work.URL != work.URL {
			return errors.New("terminal state identity mismatch")
		}
		if old.Identity == id {
			if old.Digest != digest {
				return errors.New("terminal replay changed input")
			}
			return errSpineAlreadyCommitted
		}
		// Apply the same lower bound to pre-repair records, so replay of an
		// older request cannot displace a newer legacy observation.
		oldAt := lifecycleQueuedLowerBound(old.CompletedAt, old.QueuedAt)
		if oldAt > at || oldAt == at && old.QueuedAt >= work.QueuedAt {
			return errSpineAlreadyCommitted
		}
		for kind, deadline := range terminalIndexDeadlines(old) {
			if deadline != 0 {
				if err = batch.Delete(lifecycleIndexKey(kind, deadline, work.URL), nil); err != nil {
					return err
				}
			}
		}
	}
	if anchor == 0 {
		anchor = at
	}
	life := policy.CompletedFor
	if failed {
		life = policy.FailedFor
	}
	if excluded {
		policy.RevisitAfter = 0
	}
	row := terminalWorkState{Version: 1, Identity: id, Digest: digest, Work: work, CompletedAt: at, RetentionFrom: anchor, QueuedAt: work.QueuedAt, Failed: failed, Excluded: excluded, DetailsUntil: lifecycleDeadline(anchor, life), DedupUntil: lifecycleDeadline(anchor, policy.DedupFor), RevisitAt: lifecycleDeadline(anchor, policy.RevisitAfter)}
	raw, err = json.Marshal(row)
	if err != nil {
		return err
	}
	if len(raw) > maximumPageEventBytes {
		return errors.New("terminal metadata exceeds byte bound")
	}
	view.Lifecycle = true
	if err = s.prepareLifecycleReceipt(view, batch, work.URL); err != nil {
		return err
	}
	if err = s.requirePreparedFormat(view, batch, 24); err != nil {
		return err
	}
	if err = preparedURLSet(view, batch, key, raw); err != nil {
		return err
	}
	for kind, deadline := range terminalIndexDeadlines(row) {
		if deadline != 0 {
			if err = batch.Set(lifecycleIndexKey(kind, deadline, work.URL), []byte(id), nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// This native-only operation changes no queue/worker contract. Integration uses
// prepareTerminalState in the existing authoritative terminal transaction.
func (s *SpineStore) RecordTerminalForMaintenance(ctx context.Context, id string, work Work, at time.Time, failed bool, policy LifecyclePolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if id == "" || len(id) > 256 || len(nativeMetadataURLs(id, work.MessageID, work.RequestID)) > 0 || at.UnixNano() < 1 {
		return errors.New("stable terminal identity and positive timestamp required")
	}
	canonical, _, err := report.Normalize(work.URL)
	if err != nil {
		return err
	}
	u, err := url.Parse(canonical)
	if err != nil {
		return err
	}
	if canonical != work.URL || work.Origin != u.Scheme+"://"+u.Host || work.Site != site.Key(canonical) || work.Depth < 0 || work.Hops < 0 || !s.buckets[readyBucket(work.Site, 4096)] {
		return errors.New("invalid terminal work ownership")
	}
	refs := []string{work.URL, work.Source, work.Scope}
	refs = append(refs, nativeMetadataURLs(work.Extra, work.LastError)...)
	return s.policy.GuardMany(refs, func() error {
		return s.submit(ctx, spineRequest{apply: func(view *spineView, batch *pebble.Batch) error {
			return s.prepareTerminalState(view, batch, id, work, at.UnixNano(), failed, false, policy, 0)
		}}).err
	})
}

// TerminalMaintenance reads only a bounded time-index prefix. Retained URL
// history is never traversed to find due work. Generation checks happen again
// in the owner when a caller applies the returned obligation.
func (s *SpineStore) TerminalMaintenance(ctx context.Context, kind byte, now time.Time, limit int) ([]terminalWorkState, error) {
	return s.terminalMaintenanceAfter(ctx, kind, now, limit, "")
}

func (s *SpineStore) terminalMaintenanceAfter(ctx context.Context, kind byte, now time.Time, limit int, after string) ([]terminalWorkState, error) {
	if kind != 'd' && kind != 'u' && kind != 'r' || limit < 1 || limit > 128 || now.UnixNano() < 1 {
		return nil, errors.New("bounded lifecycle maintenance request required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	view, err := s.acquireView()
	if err != nil {
		return nil, err
	}
	defer view.reader.release()
	if _, closer, e := view.reader.Get(lifecycleReconcileKey); e == nil {
		closer.Close()
		return nil, nil
	} else if !errors.Is(e, pebble.ErrNotFound) {
		return nil, e
	}
	prefix := append([]byte("lifecycle/index/"), kind, '/')
	upper := append([]byte(nil), prefix...)
	upper[len(upper)-1]++
	iter, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
	if err != nil {
		return nil, err
	}
	defer iter.Close()
	if after != "" && (!strings.HasPrefix(after, string(prefix)) || len(after) != len(prefix)+8+sha256.Size) {
		return nil, errors.New("invalid lifecycle seek cursor")
	}
	if after == "" {
		iter.First()
	} else {
		iter.SeekGE([]byte(after))
		if iter.Valid() && string(iter.Key()) == after {
			iter.Next()
		}
	}
	var out []terminalWorkState
	for ; iter.Valid() && len(out) < limit; iter.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := iter.Key()
		if len(key) != len(prefix)+8+sha256.Size {
			return nil, errors.New("invalid lifecycle index key")
		}
		if binary.BigEndian.Uint64(key[len(prefix):]) > uint64(now.UnixNano()) {
			break
		}
		recordKey := append([]byte("lifecycle/terminal/"), key[len(prefix)+8:]...)
		raw, closer, e := view.reader.Get(recordKey)
		if e != nil {
			return nil, e
		}
		var row terminalWorkState
		e = json.Unmarshal(raw, &row)
		closer.Close()
		if e != nil {
			return nil, e
		}
		if row.Version != 1 || row.Identity != string(iter.Value()) || string(lifecycleIndexKey(kind, terminalIndexDeadlines(row)[kind], row.Work.URL)) != string(key) {
			return nil, errors.New("lifecycle obligation does not match terminal generation")
		}
		out = append(out, row)
	}
	return out, iter.Error()
}

func (s *SpineStore) prepareLifecycleReceipt(view *spineView, batch *pebble.Batch, uri string) error {
	urlKey := nativeURLKey(uri)
	if primary, e := s.preparedURLValue(view, urlKey); e != nil {
		return e
	} else if len(primary) > 0 {
		var receipt nativeURLReceipt
		if e = json.Unmarshal(primary, &receipt); e != nil {
			return e
		}
		_, host, e := report.Normalize(uri)
		if e != nil || receipt.Host != host || receipt.URI != "" && receipt.URI != uri {
			return errors.New("terminal URL receipt identity mismatch")
		}
		if !receipt.LifecycleObserved || receipt.URI == "" {
			receipt.LifecycleObserved = true
			receipt.URI = uri
			primary, e = json.Marshal(receipt)
			if e != nil {
				return e
			}
			if e = preparedURLSet(view, batch, urlKey, primary); e != nil {
				return e
			}
		}
	}
	return nil
}
