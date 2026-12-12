package originfrontier

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

// Native analysis and ordinary queue Put/Discover share network eligibility and
// request preparation. This is not another scheduler or a worker interface.
func (q *PagedQueue) preparePageDiscovery(ctx context.Context, request message.FetcherRequest, original types.Message) (readyCommand, bool, error) {
	if e := ctx.Err(); e != nil {
		return readyCommand{}, false, e
	}
	parsed, e := url.Parse(request.URI)
	if e != nil || parsed.User != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return readyCommand{}, false, errors.New("invalid discovery URL")
	}
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Fragment = ""
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	uri, _, e := report.Normalize(parsed.String())
	if e != nil {
		return readyCommand{}, false, e
	}
	parsed, e = url.Parse(uri)
	if e != nil {
		return readyCommand{}, false, e
	}
	if !util.URLHostnameAllowed(uri, q.options.AllowedHostSuffixes) || util.URLFileExcluded(uri, q.options.Extensions) {
		return readyCommand{}, false, nil
	}
	if e = q.options.Policy.Check(uri); errors.Is(e, protection.ErrBlocked) {
		return readyCommand{}, false, nil
	} else if e != nil {
		return readyCommand{}, false, e
	}
	if len(nativeMetadataURLs(string(request.RequestID), string(request.FrontierGeneration))) > 0 {
		return readyCommand{}, false, errors.New("request identity contains destination")
	}
	work := Work{URL: uri, Origin: parsed.Scheme + "://" + parsed.Host, Site: site.Key(uri), Source: request.Origin, Scope: request.ScopeRoot, Depth: request.Depth, Hops: request.Hops, RequestID: string(request.RequestID), QueuedAt: request.QueuedAt, QueueAttempts: original.Attempts}
	extra, _ := json.Marshal(readyRequestMetadata{Attempt: request.Attempt, Generation: request.FrontierGeneration})
	work.Extra = string(extra)
	return readyCommand{work: work, msg: original}, true, nil
}
