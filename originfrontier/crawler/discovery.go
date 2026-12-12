package crawler

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/iakinsey/delver/flow"
	"net/url"
	"regexp"
	"time"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"github.com/iakinsey/delver/worker"
)

// Discovery retains the ordinary worker/message contract. Native resources own
// durable analysis, detector observations and source routing. Custom targets
// retain the ordinary discovery/report fallback.
type Discovery struct {
	RepairLegacyRedirects bool
	controller            *flow.Controller
	Service               DiscoveryTarget
	Reporter              report.Writer
	Scope                 string
	MaxDepth, MaxHops     int
	AllowedHostSuffixes   []string
	Allow, Deny           *regexp.Regexp
}

var _ worker.Worker = (*Discovery)(nil)
var _ worker.ContextWorker = (*Discovery)(nil)

func (d *Discovery) SetFlow(c *flow.Controller, _ flow.Policy) { d.controller = c }
func (d *Discovery) OnComplete()                               {}
func (d *Discovery) SetReporter(r report.Writer)               { d.Reporter = r }
func (d *Discovery) OnMessage(m types.Message) (interface{}, error) {
	return d.OnMessageContext(context.Background(), m)
}
func (d *Discovery) OnMessageContext(ctx context.Context, m types.Message) (interface{}, error) {
	var analysis message.CompositeAnalysis
	if err := json.Unmarshal(m.Message, &analysis); err != nil {
		return nil, err
	}
	if d.RepairLegacyRedirects {
		if err := repairLegacyRedirect(m.Message, &analysis); err != nil {
			return nil, err
		}
	}
	base := analysis.EffectiveURI
	if base == "" {
		base = analysis.URI
	}
	base, err := Normalize(base, "")
	if err != nil {
		return nil, err
	}
	ctx, done, err := d.Service.ProtectionPolicy().Begin(ctx, base)
	if err != nil {
		return nil, err
	}
	defer done()
	var links features.URIs
	if analysis.Success && analysis.Has(features.UrlField) {
		if err := analysis.Load(features.UrlField, &links); err != nil {
			return nil, err
		}
	}
	source, _ := url.Parse(base)
	sourceSite := site.Key(base)
	requests := make([]message.FetcherRequest, 0, len(links))
	edges := make([]report.URL, 0, len(links))
	seen := make(map[string]struct{}, len(links))
	for _, link := range links {
		uri, err := Normalize(link, base)
		if err != nil {
			continue
		}
		// Multiple anchors to the same normalized URL are one discovery and
		// one source edge. Keep this delivery-local: another source page must
		// still record its edge even when the frontier already knows the URL.
		if _, duplicate := seen[uri]; duplicate {
			continue
		}
		seen[uri] = struct{}{}
		if !util.URLHostnameAllowed(uri, d.AllowedHostSuffixes) || util.URLFileExcluded(uri, d.Service.ExcludedExtensions()) {
			continue
		}
		if d.Allow != nil && !d.Allow.MatchString(uri) || d.Deny != nil && d.Deny.MatchString(uri) {
			continue
		}
		if err := d.Service.ProtectionPolicy().Check(uri); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return nil, err
		}
		target, _ := url.Parse(uri)
		targetSite := site.Key(uri)
		if d.Scope == "same_origin" && (source.Scheme != target.Scheme || source.Host != target.Host) {
			continue
		}
		if d.Scope == "same_domain" && targetSite != sourceSite {
			continue
		}
		depth, hops := analysis.Depth+1, analysis.Hops
		if targetSite != sourceSite {
			depth = 0
			hops++
		}
		if depth > d.MaxDepth || hops > d.MaxHops {
			continue
		}
		requests = append(requests, message.FetcherRequest{URI: uri, Origin: analysis.URI, ScopeRoot: analysis.ScopeRoot, Depth: depth, Hops: hops})
		edges = append(edges, report.URL{URI: uri, Origin: base})
	}
	// Native resources can commit pending work and report input together. This
	// optional capability changes no worker messages or custom target interfaces.
	if native, ok := d.Service.(interface {
		CommitAnalysis(context.Context, string, message.CompositeAnalysis, []message.FetcherRequest, []report.URL) (bool, error)
	}); ok {
		at := time.Now()
		handled, e := native.CommitAnalysis(ctx, m.ID, analysis, requests, edges)
		if handled {
			if d.controller != nil {
				d.controller.Measure("frontier_analysis_commit", time.Since(at))
			}
			return nil, e
		}
	}

	// Persist all eligible source edges, including discoveries that the frontier
	// already knows. Deduplication must not erase the recorded network.
	if d.Reporter != nil {
		reportStarted := time.Now()
		if richer, ok := d.Reporter.(interface {
			RecordDiscovery(context.Context, string, message.CompositeAnalysis, []report.URL) error
		}); ok {
			err = richer.RecordDiscovery(ctx, m.ID, analysis, edges)
		} else {
			err = d.Reporter.Discover(ctx, edges)
			if err == nil {
				err = d.Reporter.Response(ctx, analysis.URI, analysis.HTTPCode)
			}
		}
		if d.controller != nil {
			d.controller.Measure("frontier_report", time.Since(reportStarted))
		}
		if err != nil {
			return nil, err
		}
	}

	stageStarted := time.Now()
	_, err = d.Service.Discover(ctx, requests, false)
	if d.controller != nil {
		d.controller.Measure("frontier_stage", time.Since(stageStarted))
	}
	return nil, err
}
