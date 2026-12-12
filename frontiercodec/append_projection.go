package frontiercodec

// AppendProjection is an experimental synchronous append journal with a bounded
// cold projection. It is not registered in the application. The journal owns
// acknowledged changes; the database is a recoverable materialized projection.
// Selection remains resident. Projection debt is measured and bounds admission.
// Segment retirement, physical protection purge and production movement remain
// required before this experiment can be deployed.
import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	iradix "github.com/hashicorp/go-immutable-radix"
)

var appendProjectionKey = []byte("resident-append/projected-sequence")

const appendFrameLimit = 64 << 20

var appendCRC = crc32.MakeTable(crc32.Castagnoli)

type appendValue struct {
	row      Mutation
	sequence uint64
}
type appendFrame struct {
	Version  int
	Sequence uint64
	Changes  []Mutation
	at       time.Time
	bytes    int64
}
type AppendProjection struct {
	peakDebt, peakFrames, journalBytes int64
	peakAge                            time.Duration
	appendTime, projectionTime         appendTiming
	base                               Engine
	file                               *os.File
	writer                             sync.Mutex
	mu                                 sync.RWMutex
	tree                               *iradix.Tree
	pending                            []appendFrame
	sequence, projected                uint64
	debt, limit                        int64
	changed                            chan struct{}
	wake                               chan struct{}
	done                               chan struct{}
	closing                            bool
	failure                            error
	closeOnce                          sync.Once
	closeError                         error
}

func OpenAppendProjection(ctx context.Context, base Engine, path string, budget int64) (*AppendProjection, error) {
	if base == nil || budget < 1<<20 {
		return nil, errors.New("cold engine and bounded journal working budget required")
	}
	if _, ok := base.(Snapshotter); !ok {
		return nil, errors.New("cold projection requires committed views")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	valid := false
	defer func() {
		if !valid {
			f.Close()
		}
	}()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	err = parent.Sync()
	parent.Close()
	if err != nil {
		return nil, err
	}
	s := &AppendProjection{base: base, file: f, tree: iradix.New(), limit: budget, changed: make(chan struct{}), wake: make(chan struct{}, 1), done: make(chan struct{})}
	raw, err := base.Get(ctx, appendProjectionKey)
	if err == nil {
		if len(raw) != 8 {
			return nil, errors.New("invalid cold projection checkpoint")
		}
		s.projected = binary.BigEndian.Uint64(raw)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	var offset int64
	for {
		var header [8]byte
		_, err = io.ReadFull(f, header[:])
		if err == io.EOF {
			break
		}
		if err == io.ErrUnexpectedEOF {
			if err = f.Truncate(offset); err != nil {
				return nil, err
			}
			break
		}
		if err != nil {
			return nil, err
		}
		size := binary.BigEndian.Uint32(header[:4])
		if size == 0 || size > appendFrameLimit {
			return nil, errors.New("invalid append journal frame size")
		}
		body := make([]byte, size)
		_, err = io.ReadFull(f, body)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if err = f.Truncate(offset); err != nil {
				return nil, err
			}
			break
		}
		if err != nil {
			return nil, err
		}
		if crc32.Checksum(body, appendCRC) != binary.BigEndian.Uint32(header[4:]) {
			return nil, errors.New("append journal checksum mismatch")
		}
		var frame appendFrame
		if err = json.Unmarshal(body, &frame); err != nil {
			return nil, err
		}
		if frame.Version != 1 || frame.Sequence != s.sequence+1 || len(frame.Changes) < 1 || len(frame.Changes) > 128 {
			return nil, errors.New("append journal sequence/batch mismatch")
		}
		s.sequence = frame.Sequence
		frame.bytes = int64(size) + 8
		frame.at = time.Now()
		if frame.Sequence > s.projected {
			s.pending = append(s.pending, frame)
			s.debt += frame.bytes
			if s.debt > budget {
				return nil, errors.New("unprojected recovery exceeds working budget")
			}
			s.install(frame)
		}
		offset += int64(size) + 8
	}
	if s.projected > s.sequence {
		return nil, errors.New("cold projection is ahead of durable journal")
	}
	if s.debt > budget {
		return nil, errors.New("unprojected recovery exceeds bounded journal working budget")
	}
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	if err = f.Sync(); err != nil {
		return nil, err
	}
	valid = true
	go s.project()
	s.notify()
	return s, nil
}
func (s *AppendProjection) install(frame appendFrame) {
	txn := s.tree.Txn()
	for _, row := range frame.Changes {
		txn.Insert(row.Key, appendValue{row, frame.Sequence})
	}
	s.tree = txn.Commit()
}
func (s *AppendProjection) signal() { close(s.changed); s.changed = make(chan struct{}) }
func (s *AppendProjection) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *AppendProjection) Commit(ctx context.Context, rows []Mutation) error {
	if len(rows) < 1 || len(rows) > 128 {
		return errorsLimit
	}
	copies := make([]Mutation, len(rows))
	for i, row := range rows {
		if bytes.Equal(row.Key, appendProjectionKey) {
			return errors.New("reserved cold projection key")
		}
		copies[i] = Mutation{Record: Record{bytes.Clone(row.Key), bytes.Clone(row.Value)}, Delete: row.Delete}
	}
	s.writer.Lock()
	defer s.writer.Unlock()
	var body []byte
	var frame appendFrame
	for {
		s.mu.Lock()
		if s.closing || s.failure != nil {
			err := s.failure
			if err == nil {
				err = errors.New("append journal closed")
			}
			s.mu.Unlock()
			return err
		}
		if s.sequence == ^uint64(0) {
			s.mu.Unlock()
			return errors.New("append journal sequence exhausted")
		}
		frame = appendFrame{Version: 1, Sequence: s.sequence + 1, Changes: copies, at: time.Now()}
		var err error
		body, err = json.Marshal(frame)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		frame.bytes = int64(len(body)) + 8
		if len(body) > appendFrameLimit || frame.bytes > s.limit {
			s.mu.Unlock()
			return errors.New("append operation exceeds journal working budget")
		}
		if s.debt+frame.bytes <= s.limit {
			s.mu.Unlock()
			break
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var header [8]byte
	binary.BigEndian.PutUint32(header[:4], uint32(len(body)))
	binary.BigEndian.PutUint32(header[4:], crc32.Checksum(body, appendCRC))
	appendStarted := time.Now()
	_, err := s.file.Write(header[:])
	if err == nil {
		_, err = s.file.Write(body)
	}
	if err == nil {
		err = s.file.Sync()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.failure = fmt.Errorf("ambiguous append journal write: %w", err)
		s.signal()
		return s.failure
	}
	s.appendTime.add(time.Since(appendStarted))
	s.sequence = frame.Sequence
	s.debt += frame.bytes
	s.journalBytes += frame.bytes
	if s.debt > s.peakDebt {
		s.peakDebt = s.debt
	}
	if int64(len(s.pending)+1) > s.peakFrames {
		s.peakFrames = int64(len(s.pending) + 1)
	}
	s.pending = append(s.pending, frame)
	s.install(frame)
	s.signal()
	s.notify()
	return nil
}
func (s *AppendProjection) project() {
	defer close(s.done)
	for {
		s.mu.Lock()
		if s.failure != nil {
			s.mu.Unlock()
			return
		}
		if len(s.pending) == 0 {
			if s.closing {
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			<-s.wake
			continue
		}
		// Take only work already waiting. No timer delays low-load commits. Up to127
		// mutations leave room for the atomic projection checkpoint in each batch.
		var selected []appendFrame
		var writes []Mutation
		for _, frame := range s.pending {
			if len(writes)+len(frame.Changes) > 127 {
				break
			}
			selected = append(selected, frame)
			writes = append(writes, frame.Changes...)
		}
		if len(selected) == 0 {
			selected = append(selected, s.pending[0])
			writes = append(writes, s.pending[0].Changes...)
		}
		last := selected[len(selected)-1].Sequence
		s.mu.Unlock()
		// A128-mutation event projects in two synchronous batches. Its journal overlay
		// stays authoritative until every mutation and the checkpoint are durable.
		projectStarted := time.Now()
		var err error
		if len(writes) > 127 {
			err = s.base.Commit(context.Background(), writes[:127])
			writes = writes[127:]
		}
		if err == nil {
			writes = append(writes, Mutation{Record: Record{appendProjectionKey, number(last)}})
			err = s.base.Commit(context.Background(), writes)
		}
		s.mu.Lock()
		s.projectionTime.add(time.Since(projectStarted))
		if age := time.Since(selected[0].at); age > s.peakAge {
			s.peakAge = age
		}
		if err != nil {
			s.failure = fmt.Errorf("cold projection failed: %w", err)
			s.signal()
			s.mu.Unlock()
			return
		}
		txn := s.tree.Txn()
		for _, frame := range selected {
			for _, row := range frame.Changes {
				if value, ok := txn.Get(row.Key); ok && value.(appendValue).sequence <= last {
					txn.Delete(row.Key)
				}
			}
			s.debt -= frame.bytes
		}
		s.tree = txn.Commit()
		s.projected = last
		s.pending = s.pending[len(selected):]
		s.signal()
		s.mu.Unlock()
	}
}

type appendReadView struct {
	base ReadView
	tree *iradix.Tree
}

func (s *AppendProjection) ReadView(ctx context.Context) (ReadView, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.failure != nil {
		return nil, s.failure
	}
	if s.closing {
		return nil, errors.New("append journal closed")
	}
	base, err := s.base.(Snapshotter).ReadView(ctx)
	if err != nil {
		return nil, err
	}
	return &appendReadView{base, s.tree}, nil
}
func (v *appendReadView) Close() error { return v.base.Close() }
func (v *appendReadView) Get(ctx context.Context, key []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if value, ok := v.tree.Get(key); ok {
		row := value.(appendValue).row
		if row.Delete {
			return nil, ErrNotFound
		}
		return bytes.Clone(row.Value), nil
	}
	return v.base.Get(ctx, key)
}
func (v *appendReadView) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	if limit < 1 || limit > 128 {
		return nil, errorsLimit
	}
	var out []Record
	var cold []Record
	var exhausted bool
	cursor := bytes.Clone(after)
	iter := v.tree.Root().Iterator()
	iter.SeekPrefix(prefix)
	hotKey, hotValue, hotOK := iter.Next()
	for hotOK && bytes.Compare(hotKey, after) <= 0 {
		hotKey, hotValue, hotOK = iter.Next()
	}
	for len(out) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(cold) == 0 && !exhausted {
			var err error
			cold, err = v.base.Scan(ctx, prefix, cursor, 128)
			if err != nil {
				return nil, err
			}
			exhausted = len(cold) < 128
			if len(cold) > 0 {
				cursor = bytes.Clone(cold[len(cold)-1].Key)
			}
		}
		if len(cold) == 0 && !hotOK {
			break
		}
		useHot := hotOK && (len(cold) == 0 || bytes.Compare(hotKey, cold[0].Key) <= 0)
		if useHot {
			key := hotKey
			row := hotValue.(appendValue).row
			if len(cold) > 0 && bytes.Equal(key, cold[0].Key) {
				cold = cold[1:]
			}
			if !row.Delete {
				out = append(out, Record{bytes.Clone(key), bytes.Clone(row.Value)})
			}
			hotKey, hotValue, hotOK = iter.Next()
		} else {
			out = append(out, cold[0])
			cold = cold[1:]
		}
	}
	return out, nil
}
func (s *AppendProjection) Get(ctx context.Context, key []byte) ([]byte, error) {
	view, err := s.ReadView(ctx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return view.Get(ctx, key)
}
func (s *AppendProjection) Scan(ctx context.Context, prefix, after []byte, limit int) ([]Record, error) {
	view, err := s.ReadView(ctx)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return view.Scan(ctx, prefix, after, limit)
}
func (s *AppendProjection) Debt() (int64, uint64, time.Duration) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var age time.Duration
	if len(s.pending) > 0 {
		age = time.Since(s.pending[0].at)
	}
	return s.debt, s.sequence - s.projected, age
}
func (s *AppendProjection) Close() error {
	s.closeOnce.Do(func() {
		s.writer.Lock()
		s.mu.Lock()
		s.closing = true
		s.signal()
		s.mu.Unlock()
		s.notify()
		s.writer.Unlock()
		<-s.done
		s.mu.RLock()
		err := s.failure
		s.mu.RUnlock()
		s.closeError = errors.Join(err, s.file.Close())
	})
	return s.closeError
}
