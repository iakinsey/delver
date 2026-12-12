package originfrontier

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/cockroachdb/pebble/v2"
)

// ConfigureLifecycle is owned by resource preparation, before workers start.
// Persisted settings and the codec fence share the same synchronous commit.
func (s *SpineStore) ConfigureLifecycle(ctx context.Context, policy LifecyclePolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	request := spineRequest{apply: func(v *spineView, batch *pebble.Batch) error {
		old, err := s.preparedURLValue(v, []byte("lifecycle/policy"))
		if err != nil {
			return err
		}
		if bytes.Equal(old, raw) {
			format, e := s.preparedURLValue(v, []byte("format"))
			if e != nil {
				return e
			}
			if version, valid := spineFormatVersion(format); valid && version >= 29 {
				return errSpineAlreadyCommitted
			}
			return s.requirePreparedFormat(v, batch, 29)
		}
		if err = s.requirePreparedFormat(v, batch, 29); err != nil {
			return err
		}
		if len(old) == 0 && v.Pending > 0 {
			if err = preparedURLSet(v, batch, lifecycleActivityCursorKey, []byte(`{"Sequence":0,"Slot":0}`)); err != nil {
				return err
			}
		}
		v.Lifecycle = true
		if err = preparedURLSet(v, batch, []byte("lifecycle/policy"), raw); err != nil {
			return err
		}
		iter, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: []byte("lifecycle/terminal/"), UpperBound: []byte("lifecycle/terminal0")})
		if e != nil {
			return e
		}
		present := iter.First()
		e = iter.Error()
		iter.Close()
		if e != nil {
			return e
		}
		if !present {
			return preparedURLSet(v, batch, lifecycleReconcileKey, nil)
		}
		return preparedURLSet(v, batch, lifecycleReconcileKey, []byte(`{"cursor":""}`))
	}, committed: func() { s.lifecyclePolicy.Store(&policy) }}
	if err = s.submit(ctx, request).err; err != nil {
		return err
	}
	// The no-write replay path intentionally has no committed callback.
	s.lifecyclePolicy.Store(&policy)
	return nil
}

var lifecycleReconcileKey = []byte("lifecycle/reconcile")

// Policy changes are reconciled through bounded owner transactions. Selection
// does not traverse history; due processing waits for the durable cursor to
// finish so an old deadline cannot expire work under a new policy.
func (s *SpineStore) ReconcileLifecyclePolicy(ctx context.Context, limit int) (scanned int, done bool, err error) {
	if limit < 1 || limit > 128 {
		return 0, false, errors.New("bounded lifecycle reconciliation required")
	}
	fence := s.policy.WriteFence()
	var refs []string
	err = s.submit(ctx, spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(refs, func() error {
			if e := fence(); e != nil {
				return e
			}
			return commit()
		})
	}, apply: func(v *spineView, batch *pebble.Batch) error {
		raw, e := s.preparedURLValue(v, lifecycleReconcileKey)
		if e != nil {
			return e
		}
		if len(raw) == 0 {
			done = true
			return errSpineAlreadyCommitted
		}
		var progress struct {
			Cursor []byte `json:"cursor"`
		}
		if e = json.Unmarshal(raw, &progress); e != nil {
			return e
		}
		settings, e := s.preparedURLValue(v, []byte("lifecycle/policy"))
		if e != nil {
			return e
		}
		var policy LifecyclePolicy
		if e = json.Unmarshal(settings, &policy); e != nil {
			return e
		}
		if e = policy.Validate(); e != nil {
			return e
		}
		prefix, upper := []byte("lifecycle/terminal/"), []byte("lifecycle/terminal0")
		if len(progress.Cursor) > 0 && (!bytes.HasPrefix(progress.Cursor, prefix) || len(progress.Cursor) != len(prefix)+sha256.Size) {
			return errors.New("invalid lifecycle reconciliation cursor")
		}
		iter, e := v.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upper})
		if e != nil {
			return e
		}
		defer iter.Close()
		if len(progress.Cursor) == 0 {
			iter.First()
		} else {
			iter.SeekGE(progress.Cursor)
			if iter.Valid() && bytes.Equal(iter.Key(), progress.Cursor) {
				iter.Next()
			}
		}
		size := 0
		for iter.Valid() && scanned < limit {
			if e = ctx.Err(); e != nil {
				return e
			}
			value := iter.Value()
			if scanned > 0 && size+len(value) > maximumPageEventBytes {
				break
			}
			size += len(value)
			var row terminalWorkState
			if e = json.Unmarshal(value, &row); e != nil {
				return e
			}
			if row.Version != 1 || !bytes.Equal(iter.Key(), lifecycleRecordKey(row.Work.URL)) {
				return errors.New("invalid lifecycle reconciliation row")
			}
			refs = append(refs, row.Work.URL, row.Work.Source, row.Work.Scope)
			refs = append(refs, nativeMetadataURLs(row.Work.Extra, row.Work.LastError)...)
			for kind, deadline := range terminalIndexDeadlines(row) {
				if deadline != 0 {
					if e = batch.Delete(lifecycleIndexKey(kind, deadline, row.Work.URL), nil); e != nil {
						return e
					}
				}
			}
			if row.FutureOnly {
				// A retained legacy revisit is pending work, not evidence of a
				// completed fetch at an invented timestamp.
				row.DetailsUntil = 0
				row.DedupUntil = 0
			}
			anchor := row.RetentionFrom
			if anchor == 0 {
				anchor = row.CompletedAt
			}
			life := policy.CompletedFor
			if row.Failed {
				life = policy.FailedFor
			}
			if !row.DetailsExpired && !row.FutureOnly {
				row.DetailsUntil = lifecycleDeadline(anchor, life)
			}
			if !row.DedupExpired && !row.FutureOnly {
				row.DedupUntil = lifecycleDeadline(anchor, policy.DedupFor)
			}
			// Detail expiry may have intentionally removed the original request.
			// Re-enabling revisits cannot fabricate its former traversal metadata.
			requestRetained := !row.DetailsExpired || row.RevisitAt != 0 || row.ImportedRevisitDue > 0
			row.RevisitAt = 0
			if requestRetained && !row.Excluded {
				if policy.RevisitAfter > 0 && row.ImportedRevisitDue > 0 {
					row.RevisitAt = row.ImportedRevisitDue
				} else {
					row.RevisitAt = lifecycleDeadline(anchor, policy.RevisitAfter)
				}
			}
			if row.DetailsExpired && row.RevisitAt == 0 && row.ImportedRevisitDue == 0 {
				row.Work = Work{URL: row.Work.URL, Origin: row.Work.Origin, Site: row.Work.Site}
			}
			value, e = json.Marshal(row)
			if e != nil {
				return e
			}
			if e = preparedURLSet(v, batch, iter.Key(), value); e != nil {
				return e
			}
			for kind, deadline := range terminalIndexDeadlines(row) {
				if deadline != 0 {
					if e = batch.Set(lifecycleIndexKey(kind, deadline, row.Work.URL), []byte(row.Identity), nil); e != nil {
						return e
					}
				}
			}
			progress.Cursor = bytes.Clone(iter.Key())
			scanned++
			iter.Next()
		}
		if e = iter.Error(); e != nil {
			return e
		}
		done = !iter.Valid()
		if done {
			return preparedURLSet(v, batch, lifecycleReconcileKey, nil)
		}
		raw, e = json.Marshal(progress)
		if e != nil {
			return e
		}
		return preparedURLSet(v, batch, lifecycleReconcileKey, raw)
	}}).err
	return
}
