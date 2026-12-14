package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
	"github.com/iakinsey/delver/util"
)

type nativeAnalysisGroup struct {
	terminal *TerminalObservation
	puts     []readyCommand
	edges    []report.URL
	record   *report.SavedRecord
	visited  []string
}

type nativeRepeatedAnalysisResult struct {
	decision RepeatedPageDecision
	source   *codec.RepeatedSourceEvent
	err      error
}

// CommitAnalysis is an OPTIONAL resource capability, not a worker or queue
// contract. Only an explicitly bound native projection uses it. Other resource
// implementations keep the ordinary discovery/report interfaces unchanged.
// Detector preparation remains the discovery worker's responsibility; this
// durability boundary does not replace or bypass its decisions.
func (q *PagedQueue) CommitAnalysis(ctx context.Context, id string, analysis message.CompositeAnalysis, requests []message.FetcherRequest, edges []report.URL) (handled bool, returnErr error) {
	defer func() {
		if handled && returnErr == nil {
			returnErr = q.finishSurveyAnalysis(ctx, analysis)
		}
	}()
	if q.reportReceiver.Load() == nil || q.options.SynchronousGraph && !q.options.NativeURLAccounting {
		if q.options.RepeatedPages != nil && q.options.RepeatedPages.Mode != "off" || q.options.Traps != nil && q.options.Traps.Enabled {
			return true, errors.New("repeated-page processing requires bound native report projection")
		}
		return false, nil
	}
	if q.options.NativeURLAccounting && !q.nativeURLAccounting.Load() {
		return true, errors.New("native URL accounting preparation is incomplete")
	}
	if q.pageClosing.Load() {
		return true, ErrClosed
	}
	if id == "" || len(id) > 256 {
		return true, errors.New("stable analysis delivery identity required")
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return true, e
	}
	if e = ctx.Err(); e != nil {
		return true, e
	}
	for _, uri := range []string{analysis.URI, analysis.EffectiveURI} {
		if uri != "" {
			if e = q.options.Policy.Check(uri); e != nil {
				return true, e
			}
		}
	}
	if !q.options.NativeSourceRouting {
		ctx = context.WithValue(ctx, analysisReportBatchKey{}, true)
		defer q.signalReports()
	}
	repeated := false
	var repeatedSource *codec.RepeatedSourceEvent
	var repeatedDone <-chan nativeRepeatedAnalysisResult
	trapsEnabled := q.options.Traps != nil && q.options.Traps.Enabled
	if settings := q.options.RepeatedPages; settings != nil && settings.Mode != "off" {
		var links features.URIs
		if analysis.Has(features.UrlField) {
			if err := analysis.Load(features.UrlField, &links); err != nil {
				return true, err
			}
		}
		if trapsEnabled {
			// Independent evidence owners can prepare/commit concurrently. The
			// existing delivery joins both before publishing any discoveries;
			// no new worker, execution permit, or outstanding delivery is added.
			done := make(chan nativeRepeatedAnalysisResult, 1)
			repeatedDone = done
			go func() {
				decision, source, err := q.repeatedAnalysisInput(ctx, id, analysis, links, *settings)
				done <- nativeRepeatedAnalysisResult{decision: decision, source: source, err: err}
			}()
		} else {
			decision, source, err := q.repeatedAnalysisInput(ctx, id, analysis, links, *settings)
			if err != nil {
				return true, err
			}
			repeated = decision.Repeated
			repeatedSource = source
		}
	}
	var trapBlocked bool
	var trapErr error
	if trapsEnabled {
		trapBlocked, trapErr = q.observeGatewayAnalysis(ctx, id, analysis, *q.options.Traps)
		if trapErr == nil && !trapBlocked {
			trapBlocked, trapErr = q.ObserveTrapAnalysis(ctx, id, analysis, *q.options.Traps)
		}
	}
	if repeatedDone != nil {
		result := <-repeatedDone // Join even when trap processing failed/cancelled.
		if result.err != nil {
			return true, result.err
		}
		repeated = result.decision.Repeated
		repeatedSource = result.source
	}
	if trapErr != nil {
		return true, trapErr
	}
	if trapBlocked {
		requests = nil
	}
	groups := make([]nativeAnalysisGroup, len(sources))
	known := make([]map[string]int, len(sources))
	for _, request := range requests {
		put, allowed, e := q.preparePageDiscovery(ctx, request, types.Message{})
		if e != nil {
			return true, e
		}
		if !allowed {
			continue
		}
		put.work.Repeated = repeated
		node := q.ownerIndex(put.work.Site)
		if known[node] == nil {
			known[node] = map[string]int{}
		}
		if at, duplicate := known[node][put.work.URL]; duplicate {
			if betterPath(put.work, groups[node].puts[at].work) {
				groups[node].puts[at] = put
			}
			continue
		}
		known[node][put.work.URL] = len(groups[node].puts)
		groups[node].puts = append(groups[node].puts, put)
	}
	edgeSeen := map[[2]string]bool{}
	for _, edge := range edges {
		uri, _, e := report.Normalize(edge.URI)
		if e != nil {
			return true, e
		}
		if !util.URLHostnameAllowed(uri, q.options.AllowedHostSuffixes) || util.URLFileExcluded(uri, q.options.Extensions) {
			continue
		}
		if e = q.options.Policy.Check(uri); errors.Is(e, protection.ErrBlocked) {
			continue
		} else if e != nil {
			return true, e
		}
		edge.URI = uri
		key := [2]string{edge.URI, edge.Origin}
		if edgeSeen[key] {
			continue
		}
		edgeSeen[key] = true
		node := q.ownerIndex(site.Key(uri))
		groups[node].edges = append(groups[node].edges, edge)
	}
	record := report.RecordFromAnalysis(id, analysis)
	if record.Key == "" || record.Host == "" {
		return true, errors.New("analysis has no valid saved-record identity")
	}
	node := q.ownerIndex(site.Key(record.URI))
	terminal, err := q.terminalObservation(ctx, analysis, trapBlocked)
	if err != nil {
		return true, err
	}
	groups[node].terminal = terminal
	groups[node].record = &record
	if analysis.HTTPCode >= 100 && analysis.HTTPCode <= 599 {
		groups[node].visited = []string{record.URI}
	}
	if q.options.SynchronousGraph {
		// For nonzero purge depth, record raw incoming-link evidence before any
		// discovery can enter the asynchronous routing path. Native URL counts
		// and ordinary report checkpoints still follow their original protocol.
		for _, group := range groups {
			for offset := 0; offset < len(group.edges); offset += 128 {
				if err := q.reportReceiver.Load().CommitNativeRawEdges(ctx, group.edges[offset:min(offset+128, len(group.edges))]); err != nil {
					return true, err
				}
			}
		}
	}
	if q.options.NativeSourceRouting {
		var err error
		if repeatedSource != nil {
			err = q.commitRepeatedRoutedAnalysis(ctx, id, sources, node, groups, *repeatedSource)
		} else {
			err = q.commitRoutedAnalysis(ctx, id, sources, node, groups)
		}
		q.signalReports()
		return true, err
	}
	delivery := sha256.Sum256([]byte(id))
	done := make(chan error, len(groups))
	started := 0
	for node, g := range groups {
		if len(g.puts)+len(g.edges)+len(g.visited) == 0 && g.record == nil {
			continue
		}
		started++
		go func(node int, g nativeAnalysisGroup) {
			chunks := max(1, (len(g.puts)+127)/128, (len(g.edges)+127)/128)
			for part := 0; part < chunks; part++ {
				if e := ctx.Err(); e != nil {
					done <- e
					return
				}
				input := NativeEffects{}
				puts := g.puts[min(part*128, len(g.puts)):min((part+1)*128, len(g.puts))]
				for _, put := range puts {
					input.Work = append(input.Work, put.work)
				}
				input.Edges = g.edges[min(part*128, len(g.edges)):min((part+1)*128, len(g.edges))]
				if part == 0 {
					input.Record, input.Visited = g.record, g.visited
				}
				raw, e := json.Marshal(input)
				if e != nil {
					done <- e
					return
				}
				digest := sha256.Sum256(raw)
				input.Identity = fmt.Sprintf("analysis-%x-%s-%d-%x", delivery, sources[node].Source, part, digest)
				// Accounting authority is a storage migration, not a new delivery.
				// Keep the pre-cutover identity so an unfinished queue receipt can
				// recognize its already committed effects after verified import.
				input.AccountURLs = q.nativeURLAccounting.Load()
				// The raw-prefix digest identifies replay BEFORE bounded scheduling hints
				// filter it. A changed cache cannot turn the same delivery into new work.
				replay, e := sources[node].Store.hasEffect(ctx, input.Identity)
				if e != nil {
					done <- e
					return
				}
				if replay {
					continue
				}
				answer := q.filterPageDiscoveries(ctx, node, puts)
				if answer.err != nil {
					done <- answer.err
					return
				}
				input.Work = nil
				for _, put := range answer.puts {
					input.Work = append(input.Work, put.work)
				}
				if len(input.Work)+len(input.Edges)+len(input.Visited) == 0 && input.Record == nil {
					continue
				}
				if _, e = sources[node].Store.CommitEffects(ctx, input); e != nil {
					// Concurrent replay may filter a different subset after the first
					// caller published its pending hints. The identity includes the raw
					// pre-filter digest, so this receipt still proves the same input.
					if errors.Is(e, errNativeEffectsReplay) {
						if committed, checkErr := sources[node].Store.hasEffect(ctx, input.Identity); checkErr == nil && committed {
							continue
						}
					}
					done <- e
					return
				}
				if len(answer.puts) > 0 {
					refs := []string{}
					for _, put := range answer.puts {
						refs = append(refs, put.work.URL, put.work.Source, put.work.Scope)
					}
					e = q.options.Policy.GuardMany(refs, func() error {
						return q.owners[node].call(ctx, readyCommand{kind: "remember_pending", puts: answer.puts}).err
					})
					if e != nil {
						done <- e
						return
					}
				}
			}
			done <- nil
		}(node, g)
	}
	for i := 0; i < started; i++ {
		e = errors.Join(e, <-done)
	}
	q.signal()
	return true, e
}

func (s *SpineStore) hasEffect(ctx context.Context, id string) (bool, error) {
	if e := ctx.Err(); e != nil {
		return false, e
	}
	view, e := s.acquireView()
	if e != nil {
		return false, e
	}
	defer view.reader.release()
	sum := sha256.Sum256([]byte(id))
	raw, closer, e := view.reader.Get(append([]byte{'j'}, sum[:]...))
	if errors.Is(e, pebble.ErrNotFound) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	defer closer.Close()
	var receipt nativeEffectIdentity
	if e = json.Unmarshal(raw, &receipt); e != nil {
		return false, e
	}
	if receipt.Sequence == 0 || receipt.Sequence >= view.Next {
		return false, errors.New("invalid committed analysis receipt")
	}
	return true, nil
}
