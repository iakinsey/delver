package queue

import (
	"github.com/iakinsey/delver/content"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/types"
)

type ContentPolicy struct {
	Retain         bool
	Repeated       repetition.Settings
	BodyFields     []string
	CrawlID, RunID string
	PurgeDepth     int
}

func (s *fileQueue) SetContentPolicy(p ContentPolicy)  { s.content = &p }
func (s *crawlQueue) SetContentPolicy(p ContentPolicy) { s.content = &p }
func prepareQueuedContent(m types.Message, options *ContentPolicy, p *protection.Policy) (types.Message, error) {
	if options == nil || m.MessageType != types.CompositeAnalysisType {
		return m, nil
	}
	clean, e := content.Message(m, options.Repeated, p, options.Retain, options.BodyFields...)
	if e != nil {
		return m, e
	}
	if e = content.EnforceMessage(clean, p, options.CrawlID, options.RunID, options.PurgeDepth); e != nil {
		return m, e
	}
	return clean, nil
}
func prepareQueuedOutputs(outputs []types.Message, options *ContentPolicy, p *protection.Policy) ([]types.Message, error) {
	clean := make([]types.Message, len(outputs))
	for i, m := range outputs {
		v, e := prepareQueuedContent(m, options, p)
		if e != nil {
			return nil, e
		}
		clean[i] = v
	}
	return clean, nil
}
