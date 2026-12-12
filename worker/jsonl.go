package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
	"sync"
	"time"
)

type JSONLParams struct {
	Path    string          `json:"path"`
	History history.Options `json:"history"`
}
type jsonlWorker struct {
	controller *flow.Controller
	bodyFields []string
	retainText bool
	repeated   *repetition.Settings
	closed     bool
	mu         sync.Mutex
	writer     *history.Writer
	options    history.Options
}

func (s *jsonlWorker) SetFlow(c *flow.Controller, _ flow.Policy) { s.controller = c }

func NewJSONLWorker(params JSONLParams) (Worker, error) {
	w, e := history.NewWriter(params.Path, params.History)
	if e != nil {
		return nil, e
	}
	return &jsonlWorker{writer: w, options: params.History}, nil
}
func (s *jsonlWorker) OnMessage(msg types.Message) (interface{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	started := time.Now()
	settings := repetition.Default()
	if s.repeated != nil {
		settings = *s.repeated
	}
	prepared, e := content.Message(msg, settings, nil, s.retainText, s.bodyFields...)
	if e != nil {
		return nil, e
	}
	raw, e := json.Marshal(prepared)
	if e != nil {
		return nil, e
	}
	if s.controller != nil {
		s.controller.Measure("sink_prepare", time.Since(started))
	}
	started = time.Now()
	e = s.writer.Append(append(raw, '\n'))
	if s.controller != nil {
		s.controller.Measure("sink_append", time.Since(started))
	}
	return nil, e
}
func (s *jsonlWorker) OnComplete() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.writer.Close()
		s.closed = true
	}
}

func (s *jsonlWorker) RefreshHistory() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.writer.Refresh()
}

func (s *jsonlWorker) PurgeMatching(ctx context.Context, match func(string) bool) error {
	s.mu.Lock()
	path := s.writer.Path()
	s.mu.Unlock()
	var last int64
	err := history.RewriteLive(ctx, path, func(line []byte) ([]byte, bool, error) {
		clean, changed, e := protection.SanitizeJSON(line, match)
		if e != nil {
			return nil, false, fmt.Errorf("purge results: %w", e)
		}
		if clean == nil {
			return nil, changed, nil
		}
		return append(bytes.TrimSpace(clean), '\n'), changed, nil
	}, func(n int64) { protection.CleanupScanned(ctx, n-last); last = n })
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		err = errors.Join(err, s.writer.Refresh())
	}
	return err
}

func (s *jsonlWorker) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	s.mu.Lock()
	path := s.writer.Path()
	s.mu.Unlock()
	return protection.VerifyJSONL(ctx, path, match)
}

func (s *jsonlWorker) ConvertHistory(ctx context.Context, options history.Options, progress func(int64)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return history.Convert(ctx, s.writer.Path(), options, progress)
	}
	return s.writer.Convert(ctx, options, progress)
}

func (s *jsonlWorker) SetContentPolicy(retain bool, settings *repetition.Settings, fields ...string) {
	s.bodyFields = append([]string{}, fields...)
	s.retainText = retain
	s.repeated = settings
}
