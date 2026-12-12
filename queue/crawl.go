package queue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dgraph-io/badger/v3"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type CrawlQueueParams struct {
	CacheBudgetMB             int           `json:"cache_budget_mb,omitempty"`
	AcceptFrontierGenerations bool          `json:"accept_frontier_generations"`
	NotifyDispatch            bool          `json:"notify_dispatch"`
	Path                      string        `json:"path"`
	CrawlID                   string        `json:"crawl_id"`
	MaxAttempts               int           `json:"max_attempts"`
	RecrawlAfter              time.Duration `json:"recrawl_after"`
}
type crawlRecord struct {
	Message  types.Message
	State    string
	Updated  int64
	Attempts int
}
type crawlQueue struct {
	residentDelivery       bool // experimental: durable unfinished records, resident delivery ownership
	waiting                queueWaitingWrites
	observer               atomic.Pointer[flow.Controller]
	commits                atomic.Uint64
	publicationOutstanding atomic.Int64
	publicationCountReady  atomic.Bool
	publicationDelta       int64        // protected by writeMu; applied only after commit
	originMu               sync.RWMutex // protects wiring from the controller startup sampler
	origins                *flow.OriginAccount
	originWindow           int
	originCursor           []byte
	accountChanges         map[string]*crawlRecord // protected by writeMu; applied after commit
	content                *ContentPolicy
	policy                 *protection.Policy
	admission
	db                             *badger.DB
	params                         CrawlQueueParams
	channel                        chan types.Message
	wake                           chan struct{}
	done                           chan struct{}
	stopped                        chan struct{}
	startOnce, stopOnce, closeOnce sync.Once
	dbMu                           sync.RWMutex
	writeMu                        sync.Mutex
	closed                         bool
	healthMu                       sync.Mutex
	lastError                      string
	frontierIdentity               func(string) (message.FetcherRequest, bool, error)
}

// SetFrontierIdentityLookup is wired before Start by the frontier publisher.
// Prepare uses its existing recovery scan to repair only confirmed old identity
// mismatches; valid retries may legitimately use different generation/request IDs.
func (s *crawlQueue) SetFrontierIdentityLookup(lookup func(string) (message.FetcherRequest, bool, error)) {
	s.frontierIdentity = lookup
}

func NewCrawlQueue(p CrawlQueueParams) (Queue, error) {
	if p.CacheBudgetMB == 0 {
		p.CacheBudgetMB = 64
	}
	if p.CacheBudgetMB < 16 || p.CacheBudgetMB > 1024 {
		return nil, fmt.Errorf("request queue cache must be between 16 and 1024 MiB")
	}
	if p.Path == "" || p.CrawlID == "" || p.MaxAttempts < 1 {
		return nil, fmt.Errorf("crawl queue requires path, crawl_id and positive max_attempts")
	}
	// Preserve the memtable's supported transaction size. The budget covers
	// read caches; two memtables/compactors bound write-side concurrency.
	budget := int64(p.CacheBudgetMB) << 20
	options := badger.DefaultOptions(p.Path).WithLogger(nil).WithSyncWrites(true).WithBlockCacheSize(budget * 3 / 4).WithIndexCacheSize(budget / 4).WithNumMemtables(2).WithNumCompactors(2)
	if e := recoverContentCompaction(p.Path, options); e != nil {
		return nil, e
	}
	db, err := badger.Open(options)
	if err != nil {
		return nil, err
	}
	return &crawlQueue{wake: make(chan struct{}, 1), db: db, params: p, channel: make(chan types.Message), done: make(chan struct{}), stopped: make(chan struct{})}, nil
}
func crawlURI(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("invalid crawl URI %q", raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String(), nil
}

// Configured cache capacity is separate from resident memory or heap usage.
func (s *crawlQueue) Performance() map[string]int64 {
	s.originMu.RLock()
	defer s.originMu.RUnlock()
	result := map[string]int64{"cache_capacity_bytes": int64(s.params.CacheBudgetMB) << 20, "committed_transactions": int64(s.commits.Load())}
	result["logical_writes"] = int64(s.waiting.logical.Load())
	result["waiting_write_batches"] = int64(s.waiting.batches.Load())
	result["grouped_writes"] = int64(s.waiting.grouped.Load())
	if s.origins != nil {
		for key, value := range s.origins.Metrics() {
			result[key] = value
		}
	}
	return result
}
func (s *crawlQueue) key(msg types.Message) ([]byte, error) {
	var req message.FetcherRequest
	if msg.MessageType != types.FetcherRequestType {
		return nil, fmt.Errorf("crawl queue accepts fetcher requests only")
	}
	if err := json.Unmarshal(msg.Message, &req); err != nil {
		return nil, err
	}
	uri, err := crawlURI(req.URI)
	if err != nil {
		return nil, err
	}
	return []byte(s.params.CrawlID + "\x00" + uri), nil
}
func (s *crawlQueue) Put(msg types.Message, priority int) error {
	return s.PutContext(context.Background(), msg, priority)
}
func (s *crawlQueue) SetProtection(p *protection.Policy) { s.policy = p }
func (s *crawlQueue) PutContext(ctx context.Context, msg types.Message, priority int) error {
	var err error
	msg, err = prepareQueuedContent(msg, s.content, s.policy)
	if err != nil {
		return err
	}
	return s.policy.GuardPayload(msg.Message, func() error { return s.putProtected(ctx, msg, priority) })
}
func (s *crawlQueue) putProtected(ctx context.Context, msg types.Message, priority int) error {
	clean, e := s.policy.SanitizePayload(msg.Message)
	if e != nil {
		return e
	}
	if clean == nil && len(msg.Message) > 0 {
		return nil
	}
	msg.Message = clean

	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-s.done:
		return fmt.Errorf("crawl queue stopped")
	default:
	}
	normalized, err := s.normalizeMessage(msg)
	if err != nil {
		return err
	}
	return s.updateCount(ctx, 1, func(txn *badger.Txn) error { return s.putRecord(txn, normalized) })
}
func (s *crawlQueue) normalizeMessage(msg types.Message) (types.Message, error) {
	_, err := s.key(msg)
	if err != nil {
		return msg, err
	}
	var normalized message.FetcherRequest
	json.Unmarshal(msg.Message, &normalized)
	normalized.URI, _ = crawlURI(normalized.URI)
	parsed, _ := url.Parse(normalized.URI)
	normalized.Host = parsed.Host
	normalized.Protocol = types.ProtocolHTTP
	if normalized.RequestID == "" {
		normalized.RequestID = types.NewV4()
	}
	msg.Message, err = json.Marshal(normalized)
	if err != nil {
		return msg, err
	}
	if msg.ID == "" {
		msg.ID = string(types.NewV4())
	}
	return msg, nil
}
func (s *crawlQueue) putRecord(txn *badger.Txn, msg types.Message) error {
	key, err := s.key(msg)
	if err != nil {
		return err
	}

	item, err := txn.Get(key)
	if err == nil {
		var old crawlRecord
		if err = item.Value(func(data []byte) error { return json.Unmarshal(data, &old) }); err != nil {
			return err
		}
		var incoming, existing message.FetcherRequest
		if err := json.Unmarshal(msg.Message, &incoming); err != nil {
			return err
		}
		if err := json.Unmarshal(old.Message.Message, &existing); err != nil {
			return err
		}
		newGeneration := s.params.AcceptFrontierGenerations && incoming.FrontierGeneration != "" && incoming.FrontierGeneration != existing.FrontierGeneration
		if newGeneration && old.State != "completed" {
			return fmt.Errorf("%w %s", ErrGenerationPending, old.State)
		}
		// A new generation owns its request identity, even when its path is
		// better. Only an update within the same generation retains the ID.
		if !newGeneration && incoming.BetterTraversalThan(existing) && old.State != "failed" {
			incoming.RequestID = existing.RequestID
			data, err := json.Marshal(incoming)
			if err != nil {
				return err
			}
			old.Message.Message = data
			if old.State == "completed" {
				old.State = "pending"
			}
			residentLeased := s.residentDelivery && s.origins != nil && s.origins.IsLeased(string(key))
			if old.State != "leased" && !residentLeased {
				if err := txn.Delete(append([]byte("outputs\x00"), key...)); err != nil {
					return err
				}
			}
			data, err = json.Marshal(old)
			if err != nil {
				return err
			}
			return s.setRecord(txn, key, data)
		}
		if old.State != "completed" || (!newGeneration && (s.params.RecrawlAfter <= 0 || time.Since(time.Unix(0, old.Updated)) < s.params.RecrawlAfter)) {
			return nil
		}
	} else if err != badger.ErrKeyNotFound {
		return err
	}
	data, err := json.Marshal(crawlRecord{Message: msg, State: "pending", Updated: time.Now().UnixNano()})
	if err != nil {
		return err
	}
	return s.setRecord(txn, key, data)
}

func (s *crawlQueue) Prepare() error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.publicationCountReady.Store(false)
	if s.closed {
		return badger.ErrDBClosed
	}
	prefix := []byte(s.params.CrawlID + "\x00")
	if err := s.db.DropPrefix(append([]byte("pending\x00"), prefix...)); err != nil {
		return err
	}
	if err := s.db.DropPrefix([]byte("active\x00" + s.params.CrawlID + "\x00")); err != nil {
		return err
	}
	counts := map[string]int64{"pending": 0, "leased": 0, "completed": 0, "failed": 0}
	rebuilt := map[string]*crawlRecord{}
	batch := s.db.NewWriteBatch()
	defer batch.Cancel()
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			var record crawlRecord
			if err := item.Value(func(data []byte) error { return json.Unmarshal(data, &record) }); err != nil {
				return err
			}
			changed := false
			if record.State == "leased" {
				record.State = "pending"
				changed = true
			}

			if s.params.AcceptFrontierGenerations && s.frontierIdentity != nil && record.State != "failed" {
				var queued message.FetcherRequest
				if err := json.Unmarshal(record.Message.Message, &queued); err != nil {
					return err
				}
				if queued.FrontierGeneration != "" && queued.FrontierGeneration != queued.RequestID {
					current, found, err := s.frontierIdentity(queued.URI)
					if err != nil {
						return err
					}
					if found && current.URI == queued.URI && current.RequestID != "" && current.FrontierGeneration == queued.FrontierGeneration && current.RequestID != queued.RequestID {
						current.QueuedAt = time.Now().UnixNano()
						record.Message.Message, err = json.Marshal(current)
						if err != nil {
							return err
						}
						record.Message.ID = string(current.RequestID)
						record.State, record.Attempts, record.Updated = "pending", 0, time.Now().UnixNano()
						if err := batch.Delete(append([]byte("outputs\x00"), item.KeyCopy(nil)...)); err != nil {
							return err
						}
						changed = true
					}
				}
			}
			if changed {
				data, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if err = batch.Set(item.KeyCopy(nil), data); err != nil {
					return err
				}
			}
			if s.origins != nil && (record.State == "pending" || record.State == "leased") {
				copy := record
				rebuilt[string(item.KeyCopy(nil))] = &copy
			}
			counts[record.State]++
			if record.State == "pending" {
				if err := batch.Set(append([]byte("active\x00"), item.KeyCopy(nil)...), nil); err != nil {
					return err
				}
				if err := batch.Set(s.pendingKey(item.KeyCopy(nil)), nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for state, count := range counts {
		data, err := json.Marshal(count)
		if err != nil {
			return err
		}
		if err := batch.Set([]byte("count\x00"+s.params.CrawlID+"\x00"+state), data); err != nil {
			return err
		}
	}
	if err := batch.Set([]byte("active_ready\x00"+s.params.CrawlID), []byte{1}); err != nil {
		return err
	}
	if err := batch.Flush(); err != nil {
		return err
	}
	s.publicationOutstanding.Store(counts["pending"] + counts["leased"])
	s.publicationCountReady.Store(true)
	for key, record := range rebuilt {
		if err := s.observeOrigin(key, record); err != nil {
			return err
		}
	}
	return nil
}

func (s *crawlQueue) Start() error {
	var err error
	s.startOnce.Do(func() {
		if err = s.Prepare(); err != nil {
			close(s.stopped)
			return
		}
		go s.perform()
	})
	return err
}
func (s *crawlQueue) perform() {
	defer close(s.stopped)
	defer s.releaseAll()
	ctx, cancel := queueContext(s.done)
	defer cancel()
	if s.origins != nil {
		s.performOrigins(ctx)
		return
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		case <-s.wake:
		}
		if s.admission.enabled() {
			counts, e := s.Counts()
			if e != nil || counts["pending"] == 0 {
				continue
			}
		}
		release, e := s.begin(ctx)
		if e != nil {
			return
		}
		var next *types.Message
		err := s.dispatchUpdate(func(txn *badger.Txn) error {
			it := txn.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()
			prefix := []byte("pending\x00" + s.params.CrawlID + "\x00")
			for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
				key := append([]byte(s.params.CrawlID+"\x00"), it.Item().Key()[len(prefix):]...)
				item, err := txn.Get(key)
				if err != nil {
					return err
				}
				var record crawlRecord
				if err := item.Value(func(data []byte) error { return json.Unmarshal(data, &record) }); err != nil {
					return err
				}
				if record.State != "pending" {
					return fmt.Errorf("invalid pending index")
				}
				record.State = "leased"
				data, _ := json.Marshal(record)
				if err := s.setRecord(txn, key, data); err != nil {
					return err
				}
				next = &record.Message
				return nil
			}
			return nil
		})
		if err == badger.ErrConflict {
			release()
			continue
		}
		if err != nil {
			release()
			log.Printf("crawl queue %s dispatch failed: %v", s.params.CrawlID, err)
			s.healthMu.Lock()
			s.lastError = err.Error()
			s.healthMu.Unlock()
			continue
		}
		s.healthMu.Lock()
		s.lastError = ""
		s.healthMu.Unlock()
		if next == nil {
			release()
		}
		if next != nil {
			s.hold(*next, release)
			if s.params.NotifyDispatch {
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
			select {
			case s.channel <- *next:
			case <-s.done:
				return
			}
		}
	}
}
func (s *crawlQueue) Stop() error {
	s.stopOnce.Do(func() { close(s.done) })
	s.startOnce.Do(func() { close(s.stopped) })
	<-s.stopped
	return nil
}
func (s *crawlQueue) Close() error {
	s.Stop()
	var err error
	s.closeOnce.Do(func() { s.dbMu.Lock(); defer s.dbMu.Unlock(); s.closed = true; err = s.db.Close() })
	if s.origins != nil {
		s.origins.Close()
	}
	return err
}
func (s *crawlQueue) GetChannel() chan types.Message { return s.channel }
func (s *crawlQueue) EndTransaction(msg types.Message, success bool) error {
	defer s.finish(msg)
	err := s.policy.GuardMany(protection.PayloadURLs(msg.Message), func() error { return s.endTransaction(msg, success, false) })
	if errors.Is(err, protection.ErrBlocked) {
		// A blocked delivery is terminal, not an outstanding lease. Keep its
		// existing payload/output references for physical cleanup, but remove it
		// from scheduling capacity immediately. No missing record is recreated.
		return s.policy.GuardMany(nil, func() error { return s.endTransaction(msg, true, true) })
	}
	return err
}
func (s *crawlQueue) endTransaction(msg types.Message, success, blocked bool) error {
	key, err := s.key(msg)
	if err != nil {
		return err
	}
	return s.updateCount(context.Background(), 1, func(txn *badger.Txn) error {
		item, err := txn.Get(key)
		if err == badger.ErrKeyNotFound && (blocked || s.policy != nil && errors.Is(s.policy.CheckPayload(msg.Message), protection.ErrBlocked)) {
			return nil
		}
		if err != nil {
			return err
		}
		var record crawlRecord
		if err = item.Value(func(data []byte) error { return json.Unmarshal(data, &record) }); err != nil {
			return err
		}
		if record.Message.ID != msg.ID {
			if blocked {
				return nil
			}
			return fmt.Errorf("stale crawl acknowledgment")
		}
		if blocked {
			record.State = "completed"
			record.Updated = time.Now().UnixNano()
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			return s.setRecord(txn, key, data)
		}
		if msg.LastError != "" && s.policy != nil {
			raw, _ := json.Marshal(map[string]string{"last_error": msg.LastError})
			clean, e := s.policy.SanitizePayload(raw)
			if e != nil {
				return e
			}
			var value map[string]string
			if e = json.Unmarshal(clean, &value); e != nil {
				return e
			}
			msg.LastError = value["last_error"]
		}
		record.Message.LastError = msg.LastError
		record.Updated = time.Now().UnixNano()
		record.State = "completed"
		var incoming, existing message.FetcherRequest
		json.Unmarshal(msg.Message, &incoming)
		json.Unmarshal(record.Message.Message, &existing)
		if success && existing.BetterTraversalThan(incoming) {
			record.State = "pending"
		}
		if success {
			if err := txn.Delete(append([]byte("outputs\x00"), key...)); err != nil {
				return err
			}
		}
		if !success {
			record.Attempts++
			record.State = "pending"
			if record.Attempts >= s.params.MaxAttempts {
				record.State = "failed"
			}
		}
		data, _ := json.Marshal(record)
		return s.setRecord(txn, key, data)
	})
}
func (s *crawlQueue) Len() int64 {
	counts, err := s.Counts()
	if err != nil {
		return -1
	}
	return counts["pending"] + counts["leased"]
}

func (s *crawlQueue) LoadOutputs(msg types.Message) ([]types.Message, bool, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.closed {
		return nil, false, badger.ErrDBClosed
	}
	key, err := s.key(msg)
	if err != nil {
		return nil, false, err
	}
	var outputs []types.Message
	err = s.db.View(func(txn *badger.Txn) error {
		item, err := txn.Get(append([]byte("outputs\x00"), key...))
		if err != nil {
			return err
		}
		return item.Value(func(data []byte) error { return json.Unmarshal(data, &outputs) })
	})
	if err == badger.ErrKeyNotFound {
		return nil, false, nil
	}
	return outputs, err == nil, err
}
func (s *crawlQueue) SaveOutputs(msg types.Message, outputs []types.Message) error {
	var err error
	outputs, err = prepareQueuedOutputs(outputs, s.content, s.policy)
	if err != nil {
		return err
	}
	return s.policy.GuardPayload(msg.Message, func() error { return s.saveProtectedOutputs(msg, outputs) })
}
func (s *crawlQueue) saveProtectedOutputs(msg types.Message, outputs []types.Message) error {
	kept := []types.Message{}
	for _, m := range outputs {
		clean, e := s.policy.SanitizePayload(m.Message)
		if e != nil {
			return e
		}
		if clean != nil || len(m.Message) == 0 {
			m.Message = clean
			kept = append(kept, m)
		}
	}
	outputs = kept

	key, err := s.key(msg)
	if err != nil {
		return err
	}
	data, err := json.Marshal(outputs)
	if err != nil {
		return err
	}
	return s.updateCount(context.Background(), 1, func(txn *badger.Txn) error { return txn.Set(append([]byte("outputs\x00"), key...), data) })
}

func (s *crawlQueue) ReferencedObjects() ([]types.UUID, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.closed {
		return nil, badger.ErrDBClosed
	}
	var result []types.UUID
	err := s.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(badger.DefaultIteratorOptions)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			key := it.Item().Key()
			if bytes.HasPrefix(key, []byte("pending\x00")) || bytes.HasPrefix(key, []byte("active\x00")) || bytes.HasPrefix(key, []byte("active_ready\x00")) || bytes.HasPrefix(key, []byte("count\x00")) {
				continue
			}

			if err := it.Item().Value(func(data []byte) error {
				refs, err := objectReferences(data)
				if err != nil {
					return err
				}
				result = append(result, refs...)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

func (s *crawlQueue) pendingKey(key []byte) []byte { return append([]byte("pending\x00"), key...) }
func (s *crawlQueue) setRecord(txn *badger.Txn, key, data []byte) error {
	var record crawlRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return err
	}
	if _, err := txn.Get([]byte("active_ready\x00" + s.params.CrawlID)); err == nil {
		oldState := ""
		if item, e := txn.Get(key); e == nil {
			var old crawlRecord
			if err := item.Value(func(data []byte) error { return json.Unmarshal(data, &old) }); err != nil {
				return err
			}
			oldState = old.State
		} else if e != badger.ErrKeyNotFound {
			return e
		}
		if oldState != record.State {
			if oldState != "" {
				if err := s.adjustCount(txn, oldState, -1); err != nil {
					return err
				}
			}
			if err := s.adjustCount(txn, record.State, 1); err != nil {
				return err
			}
		}
	} else if err != badger.ErrKeyNotFound {
		return err
	}
	activeKey := append([]byte("active\x00"), key...)
	if record.State == "pending" || record.State == "leased" {
		if err := txn.Set(activeKey, nil); err != nil {
			return err
		}
	} else {
		if err := txn.Delete(activeKey); err != nil {
			return err
		}
	}
	var err error
	if record.State == "pending" {
		err = txn.Set(s.pendingKey(key), nil)
	} else {
		err = txn.Delete(s.pendingKey(key))
	}
	if err != nil {
		return err
	}
	if err := txn.Set(key, data); err != nil {
		return err
	}
	if s.accountChanges != nil {
		s.accountChanges[string(key)] = &record
	}
	return nil
}
func (s *crawlQueue) Health() string {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	return s.lastError
}

func (s *crawlQueue) update(ctx context.Context, fn func(*badger.Txn) error) error {
	return s.updateCount(ctx, 128, fn)
}

func (s *crawlQueue) updateCount(ctx context.Context, records int, fn func(*badger.Txn) error) error {
	defer func() {
		if s.params.NotifyDispatch {
			select {
			case s.wake <- struct{}{}:
			default:
			}
		}
	}()
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.closed {
		return badger.ErrDBClosed
	}
	for attempt := 0; attempt < 16; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.coalescedTransaction(ctx, records, fn)
		if err != badger.ErrConflict {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	return badger.ErrConflict
}

func (s *crawlQueue) dispatchUpdate(fn func(*badger.Txn) error) error {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	if s.closed {
		return badger.ErrDBClosed
	}
	return s.coalescedTransaction(context.Background(), 1, fn)
}

func (s *crawlQueue) adjustCount(tx *badger.Txn, state string, delta int64) error {
	key := []byte("count\x00" + s.params.CrawlID + "\x00" + state)
	var n int64
	item, err := tx.Get(key)
	if err == nil {
		if err := item.Value(func(b []byte) error { return json.Unmarshal(b, &n) }); err != nil {
			return err
		}
	} else if err != badger.ErrKeyNotFound {
		return err
	}
	n += delta
	data, err := json.Marshal(n)
	if err != nil {
		return err
	}
	if err := tx.Set(key, data); err != nil {
		return err
	}
	if state == "pending" || state == "leased" {
		s.publicationDelta += delta
	}
	return nil
}

// Queue mutations share state counters, so competing optimistic writers cannot
// commit concurrently. Serialize them to avoid conflict storms between the pump,
// producers and acknowledgments while retaining concurrent snapshot reads.
func (s *crawlQueue) transaction(fn func(*badger.Txn) error) error {
	return s.withWriter(func() error { return s.transactionLocked(fn) })
}

func (s *crawlQueue) withWriter(fn func() error) error {
	observer := s.observer.Load()
	started := time.Now()
	s.writeMu.Lock()
	if observer != nil {
		observer.Measure("request_queue_write_wait", time.Since(started))
	}
	defer s.writeMu.Unlock()
	return fn()
}

// The caller holds writeMu through both durable commit and ownership updates.
func (s *crawlQueue) transactionLocked(fn func(*badger.Txn) error) error {
	observer := s.observer.Load()
	s.publicationDelta = 0
	defer func() { s.publicationDelta = 0 }()
	if s.origins != nil {
		s.accountChanges = map[string]*crawlRecord{}
	}
	defer func() { s.accountChanges = nil }()
	cached := s.publicationCountReady.Load()
	var count int64
	var countReady bool
	var operationErr error
	var operationTime time.Duration
	transactionStarted := time.Now()
	err := s.db.Update(func(tx *badger.Txn) error {
		operationStarted := time.Now()
		defer func() { operationTime += time.Since(operationStarted) }()
		operationErr = fn(tx)
		if operationErr != nil {
			return operationErr
		}
		if !cached {
			count, countReady, operationErr = s.publicationCount(tx)
			if operationErr != nil {
				return operationErr
			}
		}
		return nil
	})
	if observer != nil {
		observer.Measure("request_queue_operation", operationTime)
		// This includes transaction setup and synchronous commit, not only fsync.
		observer.Measure("request_queue_transaction_overhead", max(time.Duration(0), time.Since(transactionStarted)-operationTime))
	}
	if err != nil {
		// A commit error can leave durability ambiguous. Fall back to the
		// database until a successful owner transaction reconciles the count.
		if operationErr == nil {
			s.publicationCountReady.Store(false)
		}
		return err
	}
	s.commits.Add(1)
	if cached {
		s.publicationOutstanding.Add(s.publicationDelta)
	} else if countReady {
		s.publicationOutstanding.Store(count)
		s.publicationCountReady.Store(true)
	}
	accountingStarted := time.Now()
	defer func() {
		if observer != nil {
			observer.Measure("request_queue_accounting", time.Since(accountingStarted))
		}
	}()
	for key, record := range s.accountChanges {
		if err := s.observeOrigin(key, record); err != nil {
			return err
		}
	}
	return nil
}

func (s *crawlQueue) PauseDispatch(paused bool) {
	s.admission.pauseDispatch(paused)
	s.originMu.RLock()
	defer s.originMu.RUnlock()
	if s.origins != nil {
		s.origins.SetPaused(paused)
	}
}
func (s *crawlQueue) DispatchActive() int { return s.admission.dispatchActive() }
