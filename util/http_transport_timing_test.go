package util

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/report"
)

type timingTransport func(*http.Request) (*http.Response, error)

func (f timingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type blockedTimingReporter struct {
	entered chan struct{}
	release chan struct{}
}

func (r blockedTimingReporter) Discover(context.Context, []report.URL) error { return nil }
func (r blockedTimingReporter) Response(context.Context, string, int) error {
	close(r.entered)
	<-r.release
	return nil
}

type blockedTimingBody struct {
	io.Reader
	once             sync.Once
	entered, release chan struct{}
}

func (b *blockedTimingBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.Reader.Read(p)
}
func (b *blockedTimingBody) Close() error { return nil }

func TestTransportTimingExcludesReportAndCallerWaits(t *testing.T) {
	ctx := flow.WithBroker(context.Background(), flow.NewBroker(flow.DefaultExecutionLimits()))
	controller, err := flow.New(ctx, t.Name(), flow.Default(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	client := NewHTTPClientWithConfig(config.HTTPClientConfig{}).(*delverHTTPClient)
	defer client.Close()
	reporter := blockedTimingReporter{make(chan struct{}), make(chan struct{})}
	body := &blockedTimingBody{Reader: strings.NewReader("fixture"), entered: make(chan struct{}), release: make(chan struct{})}
	headerEntered, headerRelease := make(chan struct{}), make(chan struct{})
	client.Flow, client.Reporter = controller, reporter
	client.HTTP.Transport = timingTransport(func(req *http.Request) (*http.Response, error) {
		close(headerEntered)
		<-headerRelease
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: body, Request: req}, nil
	})
	result := make(chan *http.Response, 1)
	failed := make(chan error, 1)
	go func() {
		r, e := client.PerformContext(flow.FetchAttempt(ctx), "http://timing.invalid/")
		if e != nil {
			failed <- e
		}
		result <- r
	}()
	<-headerEntered
	if controller.Snapshot().Counters["timing_transport_headers_count"] != 0 {
		t.Fatal("unfinished transport counted")
	}
	close(headerRelease)
	<-reporter.entered
	counters := controller.Snapshot().Counters
	if counters["timing_transport_headers_count"] != 1 || counters["timing_report_response_count"] != 0 {
		t.Fatal("report wait contaminates transport timing", counters)
	}
	close(reporter.release)
	response := <-result
	select {
	case e := <-failed:
		t.Fatal(e)
	default:
	}
	if response == nil {
		t.Fatal("missing response")
	}
	if controller.Snapshot().Counters["timing_transport_read_count"] != 0 {
		t.Fatal("caller wait counted as a transport read")
	}
	read := make(chan error, 1)
	go func() {
		buf := make([]byte, 7)
		n, e := response.Body.Read(buf)
		if n != 7 && e == nil {
			e = io.ErrUnexpectedEOF
		}
		read <- e
	}()
	<-body.entered
	if controller.Snapshot().Counters["timing_transport_read_count"] != 0 {
		t.Fatal("unfinished read counted")
	}
	close(body.release)
	if e := <-read; e != nil {
		t.Fatal(e)
	}
	if err = response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	counters = controller.Snapshot().Counters
	if counters["timing_transport_read_count"] != 1 || counters["transport_delivered_bytes"] != 7 || counters["timing_report_response_count"] != 1 {
		t.Fatal("incorrect transport accounting", counters)
	}
}
