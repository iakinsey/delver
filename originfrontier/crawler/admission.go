package crawler

import (
	"context"
	"encoding/json"

	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
	"github.com/iakinsey/delver/worker"
)

// Admission accepts the existing seed message. There is no legacy frontier
// staging receipt, transaction adapter, or delivery generation in this worker.
type Admission struct {
	Recovery            bool
	Service             DiscoveryTarget
	Reporter            report.Writer
	AllowedHostSuffixes []string
}

var _ worker.Worker = (*Admission)(nil)
var _ worker.ContextWorker = (*Admission)(nil)

func (a *Admission) OnComplete()                 {}
func (a *Admission) SetReporter(r report.Writer) { a.Reporter = r }
func (a *Admission) OnMessage(m types.Message) (interface{}, error) {
	return a.OnMessageContext(context.Background(), m)
}
func (a *Admission) OnMessageContext(ctx context.Context, m types.Message) (interface{}, error) {
	var request message.FetcherRequest
	if err := json.Unmarshal(m.Message, &request); err != nil {
		return nil, err
	}
	uri, err := Normalize(request.URI, "")
	if err != nil {
		return nil, err
	}
	if !util.URLHostnameAllowed(uri, a.AllowedHostSuffixes) || util.URLFileExcluded(uri, a.Service.ExcludedExtensions()) {
		return nil, nil
	}
	if err := a.Service.ProtectionPolicy().Check(uri); err != nil {
		return nil, err
	}
	request.URI = uri
	if request.ScopeRoot == "" {
		request.ScopeRoot = uri
	}
	if a.Reporter != nil {
		if err := a.Reporter.Discover(ctx, []report.URL{{URI: uri, Origin: request.Origin}}); err != nil {
			return nil, err
		}
	}
	_, err = a.Service.Discover(ctx, []message.FetcherRequest{request}, !a.Recovery)
	return nil, err
}
