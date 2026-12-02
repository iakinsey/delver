package queue

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/iakinsey/delver/types"
)

type timerQueue struct {
	startOnce  sync.Once
	stopOnce   sync.Once
	delay      time.Duration
	wakeup     func() <-chan struct{}
	channel    chan types.Message
	terminate  chan bool
	terminated chan bool
}

type TimerQueueParams struct {
	Delay  time.Duration          `json:"delay"`
	Wakeup func() <-chan struct{} `json:"-"`
}

func NewTimerQueue(params TimerQueueParams) Queue {
	return &timerQueue{
		delay:      params.Delay,
		wakeup:     params.Wakeup,
		channel:    make(chan types.Message),
		terminate:  make(chan bool),
		terminated: make(chan bool),
	}
}

func (s *timerQueue) Start() error {
	s.startOnce.Do(func() { go s.perform() })

	return nil
}

func (s *timerQueue) perform() {
	defer close(s.terminated)
	changed := s.changes()
	s.notify()

	for {
		select {
		case <-time.After(s.delay):
		case <-changed:
		case <-s.terminate:

			return
		}
		// Capture before sending: capacity released while the worker is busy
		// must remain observable after it accepts this notification.
		changed = s.changes()
		s.notify()
	}
}

func (s *timerQueue) changes() <-chan struct{} {
	if s.wakeup != nil {
		return s.wakeup()
	}
	return nil
}

func (s *timerQueue) notify() {
	time, _ := json.Marshal(time.Now().Unix())

	select {
	case s.channel <- types.Message{
		ID:          string(types.NewV4()),
		MessageType: types.TimerType,
		Message:     json.RawMessage(time),
	}:
	case <-s.terminate:
	}

}

func (s *timerQueue) Stop() error {
	s.startOnce.Do(func() { close(s.terminated) })
	s.stopOnce.Do(func() { close(s.terminate) })
	<-s.terminated

	return nil
}

func (s *timerQueue) GetChannel() chan types.Message {
	return s.channel
}

func (s *timerQueue) Put(types.Message, int) error {
	return errors.New("timer queues only produce messages")
}

func (s *timerQueue) Prepare() error {
	return nil
}

func (s *timerQueue) EndTransaction(types.Message, bool) error {
	return nil
}

func (s *timerQueue) Len() int64 {
	return -1
}
