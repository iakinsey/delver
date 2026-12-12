package crawler

// AnalysisSink tests pipeline composition through the ordinary Worker interface.
// Discovery/reporting and saving share one input delivery; retry replays
// idempotent metadata writes rather than another durable intermediate queue.
import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/history"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"sync/atomic"
	"time"
)

type AnalysisSink struct {
	controller      *flow.Controller
	Extraction      worker.Worker
	Discovery       worker.Worker
	Sink            worker.Worker
	Policy          *protection.Policy
	Completions     message.AnalysisCompletionStore
	CompletionScope string
	policy          atomic.Pointer[protection.Policy]
}

func (w *AnalysisSink) OnMessage(m types.Message) (interface{}, error) {
	return w.OnMessageContext(context.Background(), m)
}
func callAnalysisWorker(ctx context.Context, w worker.Worker, m types.Message) (interface{}, error) {
	if c, ok := w.(worker.ContextWorker); ok {
		return c.OnMessageContext(ctx, m)
	}
	return w.OnMessage(m)
}
func (w *AnalysisSink) OnMessageContext(ctx context.Context, m types.Message) (out interface{}, err error) {
	policy := w.policy.Load()
	if policy == nil {
		policy = w.Policy
	}
	if err = policy.WaitHealthy(ctx); err != nil {
		return nil, err
	}
	if err = policy.CheckPayload(m.Message); err != nil {
		return nil, err
	}
	var completion *message.AnalysisCompletion
	if w.Completions != nil {
		c, e := message.NewAnalysisCompletion(m, w.CompletionScope)
		if e != nil && !errors.Is(e, message.ErrAnalysisCompletionUnavailable) {
			return nil, e
		}
		if e == nil {
			completion = &c
			done, e := w.Completions.AnalysisCompleted(ctx, c)
			if e != nil || done {
				return nil, e
			}
		}
	}
	fence := policy.WriteFence()
	var extractionErr error
	if w.Extraction != nil {
		var result interface{}
		at := time.Now()
		result, extractionErr = callAnalysisWorker(ctx, w.Extraction, m)
		if w.controller != nil {
			w.controller.Measure("frontier_extraction", time.Since(at))
		}
		// Another lease may finish while this extraction opens the object.
		// Aggregated extractor errors need not preserve os.ErrNotExist, so
		// recheck durable proof for every extraction failure, including a
		// partial result. Without proof the original failure remains visible.
		if extractionErr != nil && completion != nil {
			done, e := w.Completions.AnalysisCompleted(ctx, *completion)
			if e != nil || done {
				return nil, e
			}
		}
		if result == nil {
			return nil, extractionErr
		}
		raw, e := json.Marshal(result)
		if e != nil {
			return nil, e
		}
		m.MessageType = types.CompositeAnalysisType
		m.Message = raw
	}
	if _, err = callAnalysisWorker(ctx, w.Discovery, m); err != nil {
		return nil, err
	}
	// Discovery owns its fences. Do not hold the sink fence recursively around it.
	sinkCommitted := false
	err = policy.GuardPayload(m.Message, func() error {
		if err := fence(); err != nil {
			return err
		}
		clean, e := policy.SanitizePayload(m.Message)
		if e != nil {
			return e
		}
		if clean == nil && len(m.Message) > 0 {
			return protection.ErrBlocked
		}
		m.Message = clean
		at := time.Now()
		out, e = callAnalysisWorker(ctx, w.Sink, m)
		sinkCommitted = e == nil
		if w.controller != nil {
			w.controller.Measure("frontier_result_write", time.Since(at))
		}
		return e
	})
	if err == nil && extractionErr == nil && sinkCommitted && completion != nil {
		if err = fence(); err == nil {
			err = w.Completions.CompleteAnalysis(ctx, *completion)
		}
	}
	return out, errors.Join(err, extractionErr)
}
func (w *AnalysisSink) OnComplete() {
	if w.Extraction != nil {
		w.Extraction.OnComplete()
	}
	w.Discovery.OnComplete()
	w.Sink.OnComplete()
}
func (w *AnalysisSink) SetReporter(r report.Writer) {
	if v, ok := w.Discovery.(interface{ SetReporter(report.Writer) }); ok {
		v.SetReporter(r)
	}
}
func (w *AnalysisSink) SetFlow(c *flow.Controller, p flow.Policy) {
	w.controller = c
	if v, ok := w.Discovery.(worker.FlowAware); ok {
		v.SetFlow(c, p)
	}
	if v, ok := w.Sink.(worker.FlowAware); ok {
		v.SetFlow(c, p)
	}
}
func (w *AnalysisSink) SetContentPolicy(retain bool, s *repetition.Settings, fields ...string) {
	if v, ok := w.Sink.(interface {
		SetContentPolicy(bool, *repetition.Settings, ...string)
	}); ok {
		v.SetContentPolicy(retain, s, fields...)
	}
}
func (w *AnalysisSink) PurgeMatching(ctx context.Context, match func(string) bool) error {
	v, ok := w.Sink.(interface {
		PurgeMatching(context.Context, func(string) bool) error
	})
	if !ok {
		return errors.New("analysis sink cannot purge")
	}
	return v.PurgeMatching(ctx, match)
}

func (w *AnalysisSink) SetProtection(policy *protection.Policy) {
	w.policy.Store(policy)
}

func (w *AnalysisSink) VerifyNoMatches(ctx context.Context, match func(string) bool) error {
	v, ok := w.Sink.(interface {
		VerifyNoMatches(context.Context, func(string) bool) error
	})
	if !ok {
		return errors.New("analysis sink cannot verify cleanup")
	}
	return v.VerifyNoMatches(ctx, match)
}

func (w *AnalysisSink) ConvertHistory(ctx context.Context, options history.Options, progress func(int64)) error {
	converter, ok := w.Sink.(interface {
		ConvertHistory(context.Context, history.Options, func(int64)) error
	})
	if !ok {
		return errors.New("analysis sink cannot convert history")
	}
	return converter.ConvertHistory(ctx, options, progress)
}

// The fetched object survives until both saving and the input acknowledgment
// complete. An acknowledgment failure must not remove a retry's source object.
func (w *AnalysisSink) OnCommit(m types.Message) error {
	if c, ok := w.Extraction.(worker.MessageCommitter); ok {
		return c.OnCommit(m)
	}
	return nil
}
