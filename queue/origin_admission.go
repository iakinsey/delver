package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
)

// SetOriginAdmission is optional native-queue wiring. Custom queues keep the
// existing execution and HTTP gates without implementing this optimization.
func (s *crawlQueue) SetOriginAdmission(c *flow.Controller, local, window, hard int) {
	s.originMu.Lock()
	defer s.originMu.Unlock()
	if s.origins != nil {
		return
	}
	s.observer.Store(c)
	s.origins = c.OriginAccount(s.params.Path, local)
	s.origins.SetHardLimit(hard)
	s.admission.mu.Lock()
	paused := s.admission.paused
	s.admission.mu.Unlock()
	s.origins.SetPaused(paused)
	s.originWindow = max(1, window)
}

func (s *crawlQueue) PublicationChanges() <-chan struct{} {
	s.originMu.RLock()
	defer s.originMu.RUnlock()
	if s.origins == nil {
		return nil
	}
	return s.origins.Changes()
}
func (s *crawlQueue) originIdentity(request message.FetcherRequest) (string, string, error) {
	uri, err := crawlURI(request.URI)
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", err
	}
	return s.params.CrawlID + "\x00" + uri, u.Scheme + "://" + u.Host, nil
}
func (s *crawlQueue) observeOrigin(key string, record *crawlRecord) error {
	if s.origins == nil {
		return nil
	}
	if record == nil || record.State != "pending" && record.State != "leased" {
		s.origins.Observe(key, "", "completed")
		return nil
	}
	var request message.FetcherRequest
	if err := json.Unmarshal(record.Message.Message, &request); err != nil {
		return err
	}
	id, origin, err := s.originIdentity(request)
	if err != nil {
		return err
	}
	if id != key {
		return fmt.Errorf("request origin accounting identity mismatch")
	}
	s.origins.Observe(id, origin, record.State)
	return nil
}
func (s *crawlQueue) PublicationReady(request message.FetcherRequest) (bool, error) {
	if s.origins == nil {
		return true, nil
	}
	id, origin, err := s.originIdentity(request)
	if err != nil {
		return false, err
	}
	return s.origins.PublicationReady(id, origin), nil
}

// Optional origin-first hint. It neither owns a message nor takes a permit.
func (s *crawlQueue) PublicationOriginCapacity(origin string) (int, error) {
	s.originMu.RLock()
	defer s.originMu.RUnlock()
	if s.origins == nil {
		return int(^uint(0) >> 1), nil
	}
	return s.origins.PublicationCapacity(origin), nil
}
func (s *crawlQueue) TryPublication(request message.FetcherRequest) (func(), bool, error) {
	if s.origins == nil {
		return func() {}, true, nil
	}
	id, origin, err := s.originIdentity(request)
	if err != nil {
		return nil, false, err
	}
	cancel, ok := s.origins.TakePublication(id, origin)
	return cancel, ok, nil
}

// Legacy excess requests contribute only their usable per-origin capacity to
// the refill watermark. The separate raw count still enforces the hard limit.
func (s *crawlQueue) PublicationState() (int64, int64, error) {
	if s.origins == nil {
		n := s.Len()
		if n < 0 {
			return 0, 0, badger.ErrDBClosed
		}
		return n, n, nil
	}
	// Startup reconciliation establishes the exact committed count. Native
	// mutations publish their count delta only after synchronous commit, so
	// this hint need not start a new Badger view behind an in-flight fsync.
	s.dbMu.RLock()
	if s.closed {
		s.dbMu.RUnlock()
		return 0, 0, badger.ErrDBClosed
	}
	ready, raw := s.publicationCountReady.Load(), s.publicationOutstanding.Load()
	s.dbMu.RUnlock()
	if ready {
		if raw < 0 {
			return 0, 0, fmt.Errorf("invalid outstanding request count")
		}
		return s.origins.Occupancy(), raw, nil
	}
	counts, err := s.Counts()
	if err != nil {
		return 0, 0, err
	}
	return s.origins.Occupancy(), counts["pending"] + counts["leased"], nil
}

func (s *crawlQueue) originCandidate(ctx context.Context) ([]byte, *types.Message, func(), error) {
	var key []byte
	var next *types.Message
	var release func()
	// Keep the last seek position while empty. Read the durable count in the
	// same snapshot; callers already hold dbMu, so do not recursively call Counts.
	err := s.db.View(func(tx *badger.Txn) error {
		item, err := tx.Get([]byte("count\x00" + s.params.CrawlID + "\x00pending"))
		if err == nil {
			var pending int64
			if err := item.Value(func(b []byte) error { return json.Unmarshal(b, &pending) }); err != nil {
				return err
			}
			if pending == 0 {
				return nil
			}
		} else if err != badger.ErrKeyNotFound {
			return err
		}

		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false
		prefix := []byte("pending\x00" + s.params.CrawlID + "\x00")
		opts.Prefix = prefix
		it := tx.NewIterator(opts)
		defer it.Close()
		start := prefix
		if len(s.originCursor) > 0 {
			start = append(append([]byte{}, s.originCursor...), 0)
		}
		inspected := 0
		for it.Seek(start); it.ValidForPrefix(prefix) && inspected < s.originWindow; it.Next() {
			if err := ctx.Err(); err != nil {
				return err
			}
			inspected++
			s.originCursor = it.Item().KeyCopy(nil)
			candidateKey := append([]byte(s.params.CrawlID+"\x00"), s.originCursor[len(prefix):]...)
			item, err := tx.Get(candidateKey)
			if err != nil {
				return err
			}
			var record crawlRecord
			if err := item.Value(func(b []byte) error { return json.Unmarshal(b, &record) }); err != nil {
				return err
			}
			if record.State != "pending" {
				return fmt.Errorf("invalid pending index")
			}
			var request message.FetcherRequest
			if err := json.Unmarshal(record.Message.Message, &request); err != nil {
				return err
			}
			id, origin, err := s.originIdentity(request)
			if err != nil {
				return err
			}
			if err := s.policy.CheckPayload(record.Message.Message); errors.Is(err, protection.ErrBlocked) {
				key = candidateKey
				next = &record.Message
				return nil
			} else if err != nil {
				return err
			}
			if r, ok := s.origins.TryLease(id, origin); ok {
				key = candidateKey
				next = &record.Message
				release = r
				return nil
			}
		}
		if !it.ValidForPrefix(prefix) {
			s.originCursor = nil
		}
		return nil
	})
	return key, next, release, err
}

func (s *crawlQueue) performOrigins(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
		s.admission.mu.Lock()
		paused := s.admission.paused
		s.admission.mu.Unlock()
		if paused {
			continue
		}
		s.dbMu.RLock()
		key, next, hostRelease, err := s.originCandidate(ctx)
		s.dbMu.RUnlock()
		if err != nil {
			s.originError(err)
			continue
		}
		if next == nil {
			continue
		}
		if hostRelease == nil {
			// A blocked record is retired through the existing fenced path. It
			// never consumes execution capacity while physical cleanup waits.
			err = s.policy.GuardMany(nil, func() error { return s.endTransaction(*next, true, true) })
			if err != nil {
				s.originError(err)
			}
			continue
		}
		// Keep the existing broker's FIFO waiters. A short poll-bound attempt
		// prevents a pause or full process from holding a host credit forever.
		attempt, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		executionRelease, err := s.begin(attempt)
		cancel()
		if err != nil {
			hostRelease()
			if ctx.Err() != nil {
				return
			}
			continue
		}
		release := func() { hostRelease(); executionRelease() }
		claimed := false
		err = s.policy.GuardPayload(next.Message, func() error {
			claim := func(tx *badger.Txn) error {
				item, e := tx.Get(key)
				if e == badger.ErrKeyNotFound {
					return nil
				}
				if e != nil {
					return e
				}
				var record crawlRecord
				if e = item.Value(func(b []byte) error { return json.Unmarshal(b, &record) }); e != nil {
					return e
				}
				if record.State != "pending" || record.Message.ID != next.ID || !bytes.Equal(record.Message.Message, next.Message) {
					return nil
				}
				if !s.residentDelivery {
					record.State = "leased"
					data, e := json.Marshal(record)
					if e != nil {
						return e
					}
					if e = s.setRecord(tx, key, data); e != nil {
						return e
					}
				}
				claimed = true
				return nil
			}
			if s.residentDelivery {
				// Enqueue is already durable. A crash before durable completion
				// replays this unfinished record, just as recovery of a stored
				// lease does. Existing resident ownership prevents double delivery.
				s.dbMu.RLock()
				defer s.dbMu.RUnlock()
				if s.closed {
					return badger.ErrDBClosed
				}
				started := time.Now()
				err := s.db.View(claim)
				if observer := s.observer.Load(); observer != nil {
					observer.Measure("request_queue_claim_read", time.Since(started))
					if err == nil && claimed {
						observer.Counter("request_queue_resident_claims", 1)
					}
				}
				return err
			}
			return s.dispatchUpdate(claim)
		})
		if err != nil || !claimed {
			release()
			if err != nil && !errors.Is(err, protection.ErrBlocked) {
				s.originError(err)
			}
			continue
		}
		s.originError(nil)
		s.hold(*next, release)
		if s.params.NotifyDispatch {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
		select {
		case s.channel <- *next:
		case <-ctx.Done():
			return
		}
	}
}
func (s *crawlQueue) originError(err error) {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if err == nil {
		s.lastError = ""
	} else {
		s.lastError = err.Error()
	}
}
