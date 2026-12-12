package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
)

// Capture only durable read views. Existing owner mailboxes form a short
// barrier; ordinary writes resume as soon as every owner has pinned its view.
// No owner waits for the subsequent history scan or client download.
func captureAuditViews(ctx context.Context, sources []SpineReportSource) ([]*spineView, error) {
	type answer struct {
		index int
		view  *spineView
		err   error
	}
	ready := make(chan answer, len(sources))
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	var writers sync.WaitGroup
	for i, source := range sources {
		writers.Add(1)
		go func(i int, s *SpineStore) {
			defer writers.Done()
			entered := false
			result := s.submit(ctx, spineRequest{apply: func(_ *spineView, _ *pebble.Batch) error {
				entered = true
				view, err := s.acquireView()
				ready <- answer{index: i, view: view, err: err}
				if err != nil {
					return err
				}
				select {
				case <-release:
				case <-ctx.Done():
				}
				return errSpineAlreadyCommitted
			}})
			if !entered {
				ready <- answer{index: i, err: result.err}
			}
		}(i, source.Store)
	}
	views := make([]*spineView, len(sources))
	var failure error
	cancelled := ctx.Done()
	for completed := 0; completed < len(sources); {
		select {
		case item := <-ready:
			completed++
			views[item.index] = item.view
			if item.err != nil {
				failure = errors.Join(failure, item.err)
				unblock()
			}
		case <-cancelled:
			failure = errors.Join(failure, ctx.Err())
			unblock()
			cancelled = nil
		}
	}
	unblock()
	writers.Wait()
	if failure != nil {
		for _, view := range views {
			if view != nil {
				view.reader.release()
			}
		}
		return nil, failure
	}
	return views, nil
}

func auditDigestPart(h hash.Hash, raw []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(raw)))
	h.Write(length[:])
	h.Write(raw)
}

// Audit exports primary live-key counts and a logical checksum, never values,
// URLs, body text or fingerprints. Format2 explicitly omits Badger-only retained
// version/value-log statistics rather than presenting unknown measurements as0.
func (q *PagedQueue) Audit(ctx context.Context, out io.Writer, progress func(int64)) (frontier.AuditSummary, error) {
	summary := frontier.AuditSummary{Format: 2, Kind: "summary", Namespaces: map[string]frontier.AuditNamespace{}}
	if q.options.Policy == nil {
		return summary, errors.New("workspace protection required for storage audit")
	}
	if !q.auditBusy.CompareAndSwap(false, true) {
		return summary, errors.New("native storage audit already active")
	}
	defer q.auditBusy.Store(false)
	if q.pageClosing.Load() {
		return summary, ErrClosed
	}
	sources, err := q.NativeReportSources()
	if err != nil {
		return summary, err
	}
	fence := q.options.Policy.WriteFence()
	views, err := captureAuditViews(ctx, sources)
	if err != nil {
		return summary, err
	}
	defer func() {
		for _, view := range views {
			view.reader.release()
		}
	}()
	valid := func() error {
		if q.pageClosing.Load() {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fence(); err != nil {
			return err
		}
		for _, source := range sources {
			if source.Store.closing.Load() {
				return ErrClosed
			}
			if source.Store.view.Load().Frozen {
				return ErrFenced
			}
		}
		return nil
	}
	if err = valid(); err != nil {
		return summary, err
	}
	encoder := json.NewEncoder(out)
	if err = encoder.Encode(map[string]interface{}{"format": 2, "kind": "header", "backend": "resident-origin-first", "snapshot": "all-owner committed barrier", "shards": len(sources), "version_statistics_available": false}); err != nil {
		return summary, err
	}
	digest := sha256.New()
	for index, source := range sources {
		auditDigestPart(digest, []byte(source.Source))
		iter, err := views[index].reader.snapshot.NewIter(nil)
		if err != nil {
			return summary, err
		}
		scan := func() error {
			defer iter.Close()
			for iter.First(); iter.Valid(); iter.Next() {
				if err := valid(); err != nil {
					return err
				}
				if summary.LiveKeys%128 == 0 {
					if progress != nil {
						progress(summary.LiveKeys)
					}
				}
				key := iter.Key()
				value, err := iter.ValueAndErr()
				if err != nil {
					return err
				}
				namespace := source.Source + "/empty"
				if len(key) > 0 {
					namespace = fmt.Sprintf("%s/%02x", source.Source, key[0])
				}
				n := summary.Namespaces[namespace]
				n.LiveKeys++
				n.LiveKeyBytes += int64(len(key))
				n.LiveValueBytes += int64(len(value))
				summary.Namespaces[namespace] = n
				summary.LiveKeys++
				auditDigestPart(digest, key)
				auditDigestPart(digest, value)
			}
			return iter.Error()
		}
		if err = scan(); err != nil {
			return summary, err
		}
	}
	if err = valid(); err != nil {
		return summary, err
	}
	summary.LogicalSHA256 = hex.EncodeToString(digest.Sum(nil))
	namespaces := map[string]interface{}{}
	for name, n := range summary.Namespaces {
		namespaces[name] = map[string]int64{"live_keys": n.LiveKeys, "live_key_bytes": n.LiveKeyBytes, "live_value_bytes": n.LiveValueBytes}
	}
	if err = encoder.Encode(map[string]interface{}{"format": 2, "kind": "summary", "backend": "resident-origin-first", "version_statistics_available": false, "staged_record_census_available": false, "namespaces": namespaces, "logical_sha256": summary.LogicalSHA256, "live_keys": summary.LiveKeys, "complete": true}); err != nil {
		return summary, err
	}
	summary.Complete = true
	if progress != nil {
		progress(summary.LiveKeys)
	}
	return summary, nil
}
