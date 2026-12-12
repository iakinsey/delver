package queue

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/iakinsey/delver/protection"
	"io/fs"
	"io/ioutil"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/util"
	"github.com/pkg/errors"
)

const claimedSuffix = ".claimed"
const writingSuffix = ".writing"
const nameRegex = `[a-zA-Z0-9_-]+`
const identifierRegex = `^\d+-\d+-\d+-` + nameRegex + "$"

var errQueueEmpty = errors.New("queue is empty")

type fileQueue struct {
	preparation     sync.RWMutex // private writes may overlap; cleanup joins them before reading private files
	content         *ContentPolicy
	candidates      []fileCandidate
	candidatesReady bool
	candidatesMore  bool
	candidatesUntil time.Time
	candidateScans  atomic.Int64
	wake            chan struct{}
	policy          *protection.Policy
	admission
	failures       chan error
	healthMu       sync.Mutex
	lastError      string
	putLock        sync.Mutex
	lockFile       *os.File
	maxAttempts    int
	name           string
	path           string
	dlqPath        string
	maxPollDelay   time.Duration
	maxSize        int
	channel        chan types.Message
	terminate      chan bool
	startOnce      sync.Once
	stopOnce       sync.Once
	terminated     chan bool
	terminating    bool
	resilient      bool
	messageCounter uint64
	entityRegex    *regexp.Regexp
	reset          bool
	termLock       sync.Mutex
}

type FileQueueParams struct {
	MaxAttempts    int    `json:"max_attempts"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	DlqPath        string `json:"dlq_path"`
	MaxPollDelayMs int    `json:"max_poll_delay_ms"`
	MaxSize        int    `json:"max_size"`
	Reset          bool   `json:"reset"`
	Resilient      bool   `json:"resilient"`
}

func NewFileQueue(params FileQueueParams) Queue {
	nameRegexp, err := regexp.Compile("^" + nameRegex + "$")

	if err != nil {
		panic(err)
	}

	if !nameRegexp.MatchString(params.Name) {
		panic(fmt.Errorf("queue name %s does not conform to %s", params.Name, nameRegexp))
	}

	if err := util.GetOrCreateDir(params.Path); err != nil {
		panic(err)
	}

	if err := util.GetOrCreateDir(params.DlqPath); err != nil {
		panic(err)
	}

	entityRegex, err := regexp.Compile(identifierRegex)

	if err != nil {
		panic(err)
	}

	return &fileQueue{wake: make(chan struct{}, 1), failures: make(chan error, 1),
		name:           params.Name,
		maxAttempts:    params.MaxAttempts,
		path:           params.Path,
		dlqPath:        params.DlqPath,
		maxPollDelay:   time.Duration(params.MaxPollDelayMs) * time.Millisecond,
		maxSize:        params.MaxSize,
		channel:        make(chan types.Message),
		terminating:    false,
		terminate:      make(chan bool),
		terminated:     make(chan bool),
		resilient:      params.Resilient,
		messageCounter: 0,
		entityRegex:    entityRegex,
		reset:          params.Reset,
	}
}

func (s *fileQueue) Start() error {
	var startErr error
	s.startOnce.Do(func() {
		f, err := os.OpenFile(filepath.Join(s.path, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			startErr = err
			close(s.terminated)
			return
		}
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			startErr = errors.Wrap(err, "queue directory already in use")
			close(s.terminated)
			return
		}
		s.lockFile = f
		if err = s.Prepare(); err != nil {
			startErr = err
			syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			f.Close()
			close(s.terminated)
			return
		}
		go s.perform()
	})
	return startErr
}

func (s *fileQueue) Stop() error {
	s.startOnce.Do(func() { close(s.terminated) })
	s.stopOnce.Do(func() { close(s.terminate) })
	<-s.terminated
	return nil
}

func (s *fileQueue) setTerminating() {
	s.termLock.Lock()
	defer s.termLock.Unlock()

	s.terminating = true
}

func (s *fileQueue) isTerminating() bool {
	s.termLock.Lock()
	defer s.termLock.Unlock()

	return s.terminating
}

func (s *fileQueue) GetChannel() chan types.Message {
	return s.channel
}

func (s *fileQueue) SetProtection(p *protection.Policy) { s.policy = p }
func (s *fileQueue) Put(message types.Message, priority int) error {
	var err error
	message, err = prepareQueuedContent(message, s.content, s.policy)
	if err != nil {
		return err
	}
	return s.policy.GuardPayload(message.Message, func() error { return s.putProtected(message, priority) })
}
func (s *fileQueue) putProtected(message types.Message, priority int) error {
	s.preparation.RLock()
	defer s.preparation.RUnlock()
	clean, e := s.policy.SanitizePayload(message.Message)
	if e != nil {
		return e
	}
	if clean == nil && len(message.Message) > 0 {
		return nil
	}
	message.Message = clean

	// Prepare and synchronously persist the private file without monopolizing
	// dispatch or acknowledgments. Only publication changes queue ownership.
	select {
	case <-s.terminate:
		return errors.New("queue stopped")
	default:
	}
	sequence := atomic.AddUint64(&s.messageCounter, 1)

	timestamp := time.Now().UnixNano()
	fileName := fmt.Sprintf("%d-%d-%d-%s", priority, timestamp, sequence, s.name)
	finalPath := filepath.Join(s.path, fileName)
	writingPath := fmt.Sprintf("%s%s", finalPath, writingSuffix)
	if message.ID == "" {
		message.ID = string(types.NewV4())
	}
	payload, err := json.Marshal(message)

	if err != nil {
		return err
	}

	f, err := os.OpenFile(writingPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)

	if err != nil {
		return errors.Wrap(err, "failed to create path for queue put")
	}

	defer os.Remove(writingPath)
	defer f.Close()
	if _, err = f.Write(payload); err != nil {
		return errors.Wrap(err, "failed to write payload for queue put")
	}

	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return errors.Wrap(err, "failed to close file for queue put")
	}

	s.putLock.Lock()
	defer s.putLock.Unlock()
	select {
	case <-s.terminate:
		return errors.New("queue stopped")
	default:
	}
	if s.maxSize > 0 {
		count := s.Len()
		if count < 0 {
			return errors.New("failed to count queue records")
		}
		if count >= int64(s.maxSize) {
			return errors.New("queue capacity exceeded")
		}
	}
	// The guard keeps cleanup behind this write. Recheck the destination at
	// publication as preparation may have overlapped a new quarantine.
	if err := s.policy.CheckPayload(message.Message); err != nil {
		return err
	}
	if err := os.Rename(writingPath, finalPath); err != nil {
		return errors.Wrap(err, "failed to rename file for queue put")
	}
	s.notifyPendingLocked(fileName)

	return nil
}

func (s *fileQueue) Prepare() error {
	s.preparation.Lock()
	defer s.preparation.Unlock()
	s.putLock.Lock()
	defer s.putLock.Unlock()
	s.invalidateCandidatesLocked()
	if err := s.removePrivateOrphansLocked(); err != nil {
		return err
	}
	if err := s.restoreReplays(); err != nil {
		return err
	}
	if !s.reset {
		return nil
	}

	files, err := ioutil.ReadDir(s.path)

	if err != nil {
		return err
	}

	for _, file := range files {
		oldName := file.Name()

		if !strings.HasSuffix(oldName, claimedSuffix) {
			continue
		}

		oldPath := filepath.Join(s.path, oldName)
		newPath := filepath.Join(s.path, strings.TrimSuffix(oldName, claimedSuffix))

		if err := os.Rename(oldPath, newPath); err != nil {
			return errors.Wrap(err, "failed to rename file for queue prepare")
		}
	}

	return nil
}

func (s *fileQueue) EndTransaction(message types.Message, success bool) error {
	defer s.finish(message)
	err := s.policy.GuardMany(protection.PayloadURLs(message.Message), func() error {
		if !success && s.policy != nil {
			raw, e := json.Marshal(message)
			if e != nil {
				return e
			}
			clean, e := s.policy.SanitizePayload(raw)
			if e != nil {
				return e
			}
			if clean == nil {
				return protection.ErrBlocked
			}
			if e = json.Unmarshal(clean, &message); e != nil {
				return e
			}
		}
		return s.endTransaction(message, success)
	})
	if errors.Is(err, protection.ErrBlocked) {
		s.putLock.Lock()
		defer s.putLock.Unlock()
		delivery := message.DeliveryID
		if delivery == "" {
			delivery = message.ID
		}
		path := filepath.Join(s.path, delivery) + claimedSuffix
		for _, name := range []string{path, path + ".outputs"} {
			if e := os.Remove(name); e != nil && !os.IsNotExist(e) {
				return e
			}
		}
		return nil
	}
	return err
}
func (s *fileQueue) endTransaction(message types.Message, success bool) error {
	s.putLock.Lock()
	defer s.putLock.Unlock()
	delivery := message.DeliveryID
	if delivery == "" {
		delivery = message.ID
	}
	messagePath := filepath.Join(s.path, delivery) + claimedSuffix

	if success {
		if err := os.Remove(messagePath); err != nil && !os.IsNotExist(err) {
			return err
		}
		os.Remove(messagePath + ".outputs")
		return nil
	}

	message.Attempts++
	if s.maxAttempts > 0 && message.Attempts >= s.maxAttempts {
		payload, err := json.Marshal(message)
		if err != nil {
			return err
		}
		if err = os.WriteFile(messagePath, payload, 0600); err != nil {
			return err
		}
		if err := os.Rename(messagePath, filepath.Join(s.dlqPath, delivery)); err != nil {
			return err
		}
		if err := os.Rename(messagePath+".outputs", filepath.Join(s.dlqPath, delivery)+claimedSuffix+".outputs"); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if err = os.WriteFile(messagePath, payload, 0600); err != nil {
		return err
	}
	if err := os.Rename(messagePath, filepath.Join(s.path, delivery)); err != nil {
		return err
	}
	s.notifyPendingLocked(delivery)
	return nil
}

func (s *fileQueue) Len() int64 {
	files, err := ioutil.ReadDir(s.path)

	if err != nil {
		log.Errorf("failed to read queue directory: %s", s.path)
		return -1
	}

	var count int64
	for _, file := range files {
		name := strings.TrimSuffix(file.Name(), claimedSuffix)
		if s.entityRegex.MatchString(name) {
			count++
		}
	}
	return count
}

func (s *fileQueue) perform() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-s.terminate:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer s.releaseAll()
	defer close(s.failures)
	defer close(s.terminated)
	defer func() {
		if s.lockFile != nil {
			syscall.Flock(int(s.lockFile.Fd()), syscall.LOCK_UN)
			s.lockFile.Close()
		}
	}()
	for {
		sleepTime := time.Duration(rand.Intn(int(maxPollDelay(s.maxPollDelay))))

		select {
		case <-time.After(sleepTime):
		case <-s.wake:
		case <-s.terminate:
			return
		}
		if s.isTerminating() {
			return
		}
		{
			if s.admission.enabled() {
				pending, err := s.pendingCandidateAvailable()
				if err == nil && !pending {
					continue
				}
			}
			release, e := s.begin(ctx)
			if e != nil {
				return
			}
			message, err := s.next()
			if err != nil || message == nil {
				release()
			} else {
				s.hold(*message, release)
			}

			if err == errQueueEmpty {
				continue
			} else if err != nil {
				s.healthMu.Lock()
				s.lastError = err.Error()
				s.healthMu.Unlock()
				if !s.resilient {
					s.failures <- err
					return
				}
				log.Error(err)
			} else if message == nil && !s.resilient {
				log.Errorf("Queue %s got nil message", s.name)
			} else if message == nil {
				log.Errorf("Queue %s got nil message", s.name)
			} else {
				select {
				case s.channel <- *message:
					// Continue draining ready work. Empty queues still wait for
					// enqueue notifications or the reconciliation poll.
					select {
					case s.wake <- struct{}{}:
					default:
					}
				case <-s.terminate:
					return
				}
			}
		}
	}
}

func (s *fileQueue) next() (*types.Message, error) {
	s.putLock.Lock()
	defer s.putLock.Unlock()
	if !s.candidatesReady || len(s.candidates) == 0 && s.candidatesMore || time.Now().After(s.candidatesUntil) {
		if err := s.refillCandidatesLocked(); err != nil {
			return nil, err
		}
	}
	for len(s.candidates) > 0 {
		name := s.candidates[0].name
		copy(s.candidates, s.candidates[1:])
		s.candidates = s.candidates[:len(s.candidates)-1]

		workFile := filepath.Join(s.path, name)
		claimedPath, err := s.claimFile(workFile)

		if err == nil {
			msg, err := s.getFileMessage(claimedPath)
			if err != nil {
				if moveErr := os.Rename(claimedPath, filepath.Join(s.dlqPath, name)); moveErr != nil {
					return nil, moveErr
				}
				return nil, err
			}
			msg.DeliveryID = name
			return msg, nil
		}
	}

	return nil, errQueueEmpty
}

func (s *fileQueue) claimFile(path string) (string, error) {
	newPath := fmt.Sprintf("%s%s", path, claimedSuffix)

	return newPath, os.Rename(path, newPath)
}

func (s *fileQueue) getFileMessage(path string) (*types.Message, error) {
	contents, err := os.ReadFile(path)

	if err != nil {
		return nil, err
	}

	message := types.Message{}
	err = json.Unmarshal(contents, &message)

	return &message, errors.Wrap(err, "error while parsing message json")
}

func maxPollDelay(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Millisecond
	}
	return d
}
func sortQueueFiles(files []fs.FileInfo) {
	sort.SliceStable(files, func(i, j int) bool {
		a, b := strings.SplitN(files[i].Name(), "-", 4), strings.SplitN(files[j].Name(), "-", 4)
		if len(a) < 4 || len(b) < 4 {
			return files[i].Name() < files[j].Name()
		}
		for k := 0; k < 3; k++ {
			x, _ := strconv.ParseUint(a[k], 10, 64)
			y, _ := strconv.ParseUint(b[k], 10, 64)
			if x != y {
				return x < y
			}
		}
		return files[i].Name() < files[j].Name()
	})
}

func (s *fileQueue) PutContext(ctx context.Context, msg types.Message, priority int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Put(msg, priority)
}

func (s *fileQueue) outputPath(msg types.Message) string {
	delivery := msg.DeliveryID
	if delivery == "" {
		delivery = msg.ID
	}
	return filepath.Join(s.path, delivery) + claimedSuffix + ".outputs"
}
func (s *fileQueue) LoadOutputs(msg types.Message) ([]types.Message, bool, error) {
	data, err := os.ReadFile(s.outputPath(msg))
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var outputs []types.Message
	err = json.Unmarshal(data, &outputs)
	return outputs, true, err
}
func (s *fileQueue) SaveOutputs(msg types.Message, outputs []types.Message) error {
	var err error
	outputs, err = prepareQueuedOutputs(outputs, s.content, s.policy)
	if err != nil {
		return err
	}
	return s.policy.GuardPayload(msg.Message, func() error { return s.saveProtectedOutputs(msg, outputs) })
}
func (s *fileQueue) saveProtectedOutputs(msg types.Message, outputs []types.Message) error {
	s.preparation.RLock()
	defer s.preparation.RUnlock()
	for {
		kept := make([]types.Message, 0, len(outputs))
		for _, m := range outputs {
			clean, err := s.policy.SanitizePayload(m.Message)
			if err != nil {
				return err
			}
			if clean != nil || len(m.Message) == 0 {
				m.Message = clean
				kept = append(kept, m)
			}
		}
		outputs = kept
		data, err := json.Marshal(outputs)
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(s.path, ".outputs-*")
		if err != nil {
			return err
		}
		name := f.Name()
		publish := func() (retry bool, err error) {
			defer os.Remove(name)
			defer f.Close()
			if _, err = f.Write(data); err != nil {
				return
			}
			if err = f.Sync(); err != nil {
				return
			}
			if err = f.Close(); err != nil {
				return
			}
			s.putLock.Lock()
			defer s.putLock.Unlock()
			if err = s.policy.CheckPayload(msg.Message); err != nil {
				return
			}
			// A late child block requires a new durable filtered receipt, preserving
			// allowed output identities rather than dropping the whole delivery.
			for _, m := range outputs {
				if err = s.policy.CheckPayload(m.Message); errors.Is(err, protection.ErrBlocked) {
					return true, nil
				} else if err != nil {
					return
				}
			}
			parent := strings.TrimSuffix(s.outputPath(msg), ".outputs")
			if _, err = os.Stat(parent); os.IsNotExist(err) {
				return false, nil
			} else if err != nil {
				return
			}
			err = os.Rename(name, s.outputPath(msg))
			return
		}
		retry, err := publish()
		if err != nil || !retry {
			return err
		}
	}
}

func (s *fileQueue) ReferencedObjects() ([]types.UUID, error) {
	var result []types.UUID
	for _, directory := range []string{s.path, s.dlqPath} {
		entries, err := os.ReadDir(directory)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || entry.Name() == ".lock" || privateQueueFile(entry.Name()) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
			if err != nil {
				return nil, err
			}
			refs, err := objectReferences(data)
			if err != nil {
				return nil, err
			}
			result = append(result, refs...)
		}
	}
	return result, nil
}

func (s *fileQueue) Health() string         { s.healthMu.Lock(); defer s.healthMu.Unlock(); return s.lastError }
func (s *fileQueue) Failures() <-chan error { return s.failures }

func (s *fileQueue) PauseDispatch(paused bool) { s.admission.pauseDispatch(paused) }
func (s *fileQueue) DispatchActive() int       { return s.admission.dispatchActive() }
