package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/report"
)

func preparedLifecycleActivity(v *spineView, uri string) (bool, error) {
	canonical, _, err := report.Normalize(uri)
	if err != nil {
		return false, err
	}
	uri = canonical
	prefix := lifecycleActivePrefix(uri)
	if v.accountingWrites != nil {
		iter := v.accountingWrites.Root().Iterator()
		iter.SeekLowerBound(prefix)
		for {
			key, raw, ok := iter.Next()
			if !ok || !bytes.HasPrefix(key, prefix) {
				break
			}
			if len(raw.([]byte)) > 0 {
				if actual, _, e := readLifecycleAnalysisReference(raw.([]byte)); e != nil || actual != uri {
					return false, errors.New("activity overlay identity mismatch")
				}
				return true, nil
			}
		}
	}
	iter, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if e != nil {
		return false, e
	}
	defer iter.Close()
	for iter.SeekGE(prefix); iter.Valid() && bytes.HasPrefix(iter.Key(), prefix); iter.Next() {
		if v.accountingWrites != nil {
			if _, overridden := v.accountingWrites.Get(iter.Key()); overridden {
				continue
			}
		}
		if actual, _, e := readLifecycleAnalysisReference(iter.Value()); e != nil || actual != uri {
			return false, errors.New("activity identity mismatch")
		}
		return true, nil
	}
	return false, iter.Error()
}

// The due generation, absence of unfinished deliveries, page append and due
// index removal are one owner commit. Replaying after any crash cannot append
// a second visit or refresh a deadline. The next observation schedules its own
// next visit, rather than accumulating missed ticks while work is in flight.
func (s *SpineStore) ScheduleTerminalRevisit(ctx context.Context, expected terminalWorkState, now time.Time) (scheduled bool, err error) {
	if expected.Work.URL == "" || expected.RevisitAt < 1 || now.UnixNano() < 1 {
		return false, errors.New("exact revisit generation and positive timestamp required")
	}
	refs := []string{expected.Work.URL, expected.Work.Source, expected.Work.Scope}
	err = s.policy.GuardMany(refs, func() error {
		return s.submit(ctx, spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
			for _, key := range [][]byte{lifecycleReconcileKey, lifecycleActivityCursorKey} {
				pending, e := s.preparedURLValue(v, key)
				if e != nil {
					return e
				}
				if len(pending) > 0 {
					return errSpineAlreadyCommitted
				}
			}
			key := lifecycleRecordKey(expected.Work.URL)
			raw, e := s.preparedURLValue(v, key)
			if e != nil {
				return e
			}
			if len(raw) == 0 {
				return errSpineAlreadyCommitted
			}
			var row terminalWorkState
			if e = json.Unmarshal(raw, &row); e != nil {
				return e
			}
			if row.Version != 1 || row.Work.URL != expected.Work.URL {
				return errors.New("invalid revisit identity")
			}
			if row.Identity != expected.Identity || row.RevisitAt == 0 || row.RevisitAt != expected.RevisitAt {
				return errSpineAlreadyCommitted
			}
			if row.RevisitAt > now.UnixNano() {
				return errors.New("revisit deadline has not elapsed")
			}
			active, e := preparedLifecycleActivity(v, row.Work.URL)
			if e != nil {
				return e
			}
			if active {
				return errSpineAlreadyCommitted
			}
			work := row.Work
			work.Retry = false
			work.ID = 0
			work.MessageID = ""
			work.RequestID = ""
			work.QueueAttempts = 0
			work.LastError = ""
			var prior readyRequestMetadata
			if work.Extra != "" {
				_ = json.Unmarshal([]byte(work.Extra), &prior)
			}
			origins, overflow := mergeFutureOrigins(row.ImportedOrigins, prior.SourceOrigins)
			if overflow {
				work.Repeated = false
				work.RepeatedExempt = true
			}
			work.Extra = ""
			if len(origins) > 0 {
				metadata, e := json.Marshal(readyRequestMetadata{SourceOrigins: origins})
				if e != nil {
					return e
				}
				work.Extra = string(metadata)
			}
			work.ReadyAt = 0
			work.State = 0
			work.QueuedAt = row.RevisitAt
			digest := sha256.Sum256([]byte(row.Work.URL + "\x00" + row.Identity))
			if _, e = s.prepareAppend(v, batch, fmt.Sprintf("revisit-%x", digest), []Work{work}); e != nil {
				return e
			}
			if e = batch.Delete(lifecycleIndexKey('r', row.RevisitAt, row.Work.URL), nil); e != nil {
				return e
			}
			row.RevisitAt = 0
			row.ImportedRevisitDue = 0
			row.ImportedOrigins = nil
			raw, e = json.Marshal(row)
			if e != nil {
				return e
			}
			if e = preparedURLSet(v, batch, key, raw); e != nil {
				return e
			}
			scheduled = true
			return nil
		}}).err
	})
	if err != nil {
		scheduled = false
	}
	return
}
