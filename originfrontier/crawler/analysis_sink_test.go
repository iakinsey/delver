package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/worker"
	"path/filepath"
	"testing"
)

type analysisTestWorker struct {
	call func(types.Message) (interface{}, error)
}

func TestAnalysisSinkPurgesAndVerifiesItsSavedOutput(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p, err := protection.Open(filepath.Join(root, "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	sink, err := worker.NewJSONLWorker(worker.JSONLParams{Path: filepath.Join(root, "results.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	w := &AnalysisSink{Discovery: analysisTestWorker{call: func(types.Message) (interface{}, error) { return nil, nil }}, Sink: sink, Policy: p}
	defer w.OnComplete()
	w.SetProtection(p)
	for _, uri := range []string{"https://blocked.test/page", "https://unrelated.test/page"} {
		m, err := types.NewMessage(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: uri}, Success: true, HTTPCode: 200}, Features: map[string]interface{}{"title": "Controlled metadata"}}, types.CompositeAnalysisType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.OnMessageContext(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	match := func(uri string) bool { return uri == "https://blocked.test/page" }
	if err := w.VerifyNoMatches(ctx, match); err == nil {
		t.Fatal("verification accepted uncleared saved output")
	}
	if err := w.PurgeMatching(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err := w.VerifyNoMatches(ctx, match); err != nil {
		t.Fatal(err)
	}
	if err := w.VerifyNoMatches(ctx, func(uri string) bool { return uri == "https://unrelated.test/page" }); err == nil {
		t.Fatal("cleanup removed unrelated saved output")
	}
}

func (w analysisTestWorker) OnMessage(m types.Message) (interface{}, error) { return w.call(m) }
func (w analysisTestWorker) OnComplete()                                    {}
func TestAnalysisSinkRetainsFailureAndLateProtectionBarriers(t *testing.T) {
	for _, mode := range []string{"success", "discovery failure", "sink failure", "late block", "preexisting block", "policy change"} {
		t.Run(mode, func(t *testing.T) {
			p, e := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
			if e != nil {
				t.Fatal(e)
			}
			defer p.Close()
			m, e := types.NewMessage(message.CompositeAnalysis{FetcherResponse: message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/page"}, HTTPCode: 200, Success: true}}, types.CompositeAnalysisType)
			if e != nil {
				t.Fatal(e)
			}
			sentinel := errors.New("controlled write failure")
			discovered, saved := 0, 0
			d := analysisTestWorker{call: func(types.Message) (interface{}, error) {
				discovered++
				if mode == "policy change" {
					snapshot := p.Snapshot()
					if err := p.Update(snapshot.Revision, snapshot.Lists, snapshot.Rules); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "discovery failure" {
					return nil, sentinel
				}
				if mode == "late block" {
					_, err := p.Trigger("http://fixture.test/", "synthetic", "crawl", "run", 0)
					if !errors.Is(err, protection.ErrBlocked) {
						t.Fatal(err)
					}
				}
				return nil, nil
			}}
			sink := analysisTestWorker{call: func(types.Message) (interface{}, error) {
				saved++
				if mode == "sink failure" {
					return nil, sentinel
				}
				return nil, nil
			}}
			w := &AnalysisSink{Discovery: d, Sink: sink, Policy: p}
			if mode == "preexisting block" {
				_, _ = p.Trigger("http://fixture.test/", "synthetic", "crawl", "run", 0)
			}
			_, err := w.OnMessageContext(context.Background(), m)
			switch mode {
			case "success":
				if err != nil || discovered != 1 || saved != 1 {
					t.Fatal(err, discovered, saved)
				}
			case "discovery failure":
				if !errors.Is(err, sentinel) || saved != 0 {
					t.Fatal(err, saved)
				}
			case "sink failure":
				if !errors.Is(err, sentinel) || saved != 1 {
					t.Fatal(err, saved)
				}
			case "policy change":
				if !errors.Is(err, protection.ErrChanged) || saved != 0 {
					t.Fatal(err, saved)
				}
			case "late block":
				// GuardPayload suppresses blocked writes as a successful drop.
				if err != nil || saved != 0 {
					t.Fatal(err, saved)
				}
			default:
				if !errors.Is(err, protection.ErrBlocked) || saved != 0 {
					t.Fatal(err, saved)
				}
			}
		})
	}
}

type analysisTestExtractor struct {
	committed int
	closed    bool
}

func (w *analysisTestExtractor) OnMessage(m types.Message) (interface{}, error) {
	var response message.FetcherResponse
	if err := json.Unmarshal(m.Message, &response); err != nil {
		return nil, err
	}
	return message.CompositeAnalysis{FetcherResponse: response, Features: map[string]interface{}{"title": "Controlled fixture"}}, nil
}
func (w *analysisTestExtractor) OnComplete() { w.closed = true }
func (w *analysisTestExtractor) OnCommit(m types.Message) error {
	if m.MessageType != types.FetcherResponseType {
		return errors.New("commit received transformed payload")
	}
	w.committed++
	return nil
}
func TestProcessingKeepsOriginalAcknowledgmentAndAnalysisWireMessage(t *testing.T) {
	p, err := protection.Open(filepath.Join(t.TempDir(), "policy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	input, err := types.NewMessage(message.FetcherResponse{FetcherRequest: message.FetcherRequest{URI: "http://fixture.test/page"}, HTTPCode: 200, Success: true}, types.FetcherResponseType)
	if err != nil {
		t.Fatal(err)
	}
	extraction := &analysisTestExtractor{}
	calls := 0
	check := func(m types.Message) (interface{}, error) {
		calls++
		if m.MessageType != types.CompositeAnalysisType || m.ID != input.ID {
			t.Fatal("changed delivery identity or analysis wire format")
		}
		return nil, nil
	}
	w := &AnalysisSink{Extraction: extraction, Discovery: analysisTestWorker{call: check}, Sink: analysisTestWorker{call: check}, Policy: p}
	if _, err = w.OnMessage(input); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || extraction.committed != 0 {
		t.Fatal("processing acknowledged or deleted source prematurely", calls, extraction.committed)
	}
	if err = w.OnCommit(input); err != nil {
		t.Fatal(err)
	}
	if extraction.committed != 1 {
		t.Fatal("source commit not forwarded")
	}
	w.OnComplete()
	if !extraction.closed {
		t.Fatal("extractor lifecycle not completed")
	}
}
