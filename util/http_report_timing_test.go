package util

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/iakinsey/delver/config"
	"github.com/iakinsey/delver/flow"
	"github.com/iakinsey/delver/report"
)

type timingReporter struct{ responseError, discoveryError error }

func (r timingReporter) Discover(context.Context, []report.URL) error { return r.discoveryError }
func (r timingReporter) Response(context.Context, string, int) error  { return r.responseError }

func TestHTTPReportWaitMetricsIncludeFailedWrites(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "fixture")
	}))
	defer server.Close()
	sentinel := errors.New("controlled report write failure")
	for _, test := range []struct {
		name, path           string
		reporter             timingReporter
		responses, redirects int64
		wantError            bool
	}{
		{"success", "/final", timingReporter{}, 1, 0, false},
		{"response failure", "/final", timingReporter{responseError: sentinel}, 1, 0, true},
		{"redirect", "/redirect", timingReporter{}, 2, 1, false},
		{"redirect failure", "/redirect", timingReporter{discoveryError: sentinel}, 1, 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := flow.WithBroker(context.Background(), flow.NewBroker(flow.DefaultExecutionLimits()))
			controller, err := flow.New(ctx, t.Name(), flow.Default(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer controller.Close()
			client := NewHTTPClientWithConfig(config.HTTPClientConfig{}).(*delverHTTPClient)
			client.Flow, client.Reporter = controller, test.reporter
			response, err := client.PerformContext(flow.FetchAttempt(ctx), server.URL+test.path)
			if response != nil && response.Body != nil {
				response.Body.Close()
			}
			if (err != nil) != test.wantError {
				t.Fatalf("unexpected error: %v", err)
			}
			if test.wantError && !errors.Is(err, sentinel) {
				t.Fatalf("report failure lost: %v", err)
			}
			counters := controller.Snapshot().Counters
			if counters["timing_report_response_count"] != test.responses || counters["timing_report_redirect_count"] != test.redirects {
				t.Fatalf("report timings missing: %v", counters)
			}
		})
	}
}
