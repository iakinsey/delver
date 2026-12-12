package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

type routedAnalysisPlan struct {
	parts    []RoutingPart
	version  uint8
	delivery [32]byte
	chunk    int
}

func (p *routedAnalysisPlan) next(groups []nativeAnalysisGroup, source int, accounting bool) (NativeEffects, error) {
	input, remaining := sourceRoutingInput(groups, source, p.parts, p.chunk == 0, p.version)
	p.parts = remaining
	var err error
	input.Identity, err = sourceRoutingIdentity(p.delivery, p.chunk, input)
	p.chunk++
	input.AccountURLs = accounting
	return input, err
}

func (q *PagedQueue) commitRoutedAnalysis(ctx context.Context, id string, sources []SpineReportSource, source int, groups []nativeAnalysisGroup) error {
	plan, err := prepareRoutedAnalysis(ctx, id, sources, source, groups)
	if err != nil {
		return err
	}
	return q.finishRoutedAnalysis(ctx, sources, source, groups, &plan)
}

func (q *PagedQueue) finishRoutedAnalysis(ctx context.Context, sources []SpineReportSource, source int, groups []nativeAnalysisGroup, plan *routedAnalysisPlan) error {
	for plan.chunk == 0 || len(plan.parts) > 0 {
		input, err := plan.next(groups, source, q.nativeURLAccounting.Load())
		if err != nil {
			return err
		}
		if _, err = sources[source].Store.CommitEffects(ctx, input); err != nil {
			return err
		}
	}
	if plan.version < 3 && groups[source].terminal != nil {
		return sources[source].Store.finishLegacyAnalysisActivity(ctx, groups[source].terminal.Work)
	}
	return nil
}

func prepareRoutedAnalysis(ctx context.Context, id string, sources []SpineReportSource, source int, groups []nativeAnalysisGroup) (routedAnalysisPlan, error) {
	delivery := sha256.Sum256([]byte(id))
	parts := sourceRoutingParts(sources, groups, 128)
	legacy, _ := sourceRoutingInput(groups, source, append([]RoutingPart(nil), parts...), true, 0)
	legacyID, err := sourceRoutingIdentity(delivery, 0, legacy)
	if err != nil {
		return routedAnalysisPlan{}, err
	}
	replay, err := sources[source].Store.hasEffect(ctx, legacyID)
	if err != nil {
		return routedAnalysisPlan{}, err
	}
	version := uint8(0)
	if !replay {
		// Finish a committed delivery using its original chunk identities.
		// Only new deliveries use the current 64-record layout.
		small := sourceRoutingPartsBound(sources, groups, 16, 8)
		first, _ := sourceRoutingInput(groups, source, append([]RoutingPart(nil), small...), true, 1)
		firstID, err := sourceRoutingIdentity(delivery, 0, first)
		if err != nil {
			return routedAnalysisPlan{}, err
		}
		committed, err := sources[source].Store.hasEffect(ctx, firstID)
		if err != nil {
			return routedAnalysisPlan{}, err
		}
		if committed {
			parts, version = sourceRoutingParts(sources, groups, 16), 1
		} else {
			parts, version = sourceRoutingParts(sources, groups, 64), 2
			if groups[source].terminal != nil {
				probeParts := sourceRoutingPartsBound(sources, groups, 64, 8)
				probe, _ := sourceRoutingInput(groups, source, probeParts, true, 2)
				probeID, err := sourceRoutingIdentity(delivery, 0, probe)
				if err != nil {
					return routedAnalysisPlan{}, err
				}
				committed, err := sources[source].Store.hasEffect(ctx, probeID)
				if err != nil {
					return routedAnalysisPlan{}, err
				}
				if !committed {
					version = 3
				}
			}
		}
	}
	return routedAnalysisPlan{parts: parts, version: version, delivery: delivery}, nil
}

// Existing source receipts pin their layout through interrupted replay.
func sourceRoutingParts(sources []SpineReportSource, groups []nativeAnalysisGroup, size int) []RoutingPart {
	return sourceRoutingPartsBound(sources, groups, size, 0)
}

// Compatibility probes materialize only the first bounded transaction.
func sourceRoutingPartsBound(sources []SpineReportSource, groups []nativeAnalysisGroup, size, limit int) []RoutingPart {
	var parts []RoutingPart
	for node, group := range groups {
		chunks := max((len(group.puts)+size-1)/size, (len(group.edges)+size-1)/size)
		for at := 0; at < chunks; at++ {
			part := RoutingPart{Target: sources[node].Source}
			for _, put := range group.puts[min(at*size, len(group.puts)):min((at+1)*size, len(group.puts))] {
				part.Work = append(part.Work, put.work)
			}
			part.Edges = group.edges[min(at*size, len(group.edges)):min((at+1)*size, len(group.edges))]
			parts = append(parts, part)
			if limit > 0 && len(parts) == limit {
				return parts
			}
		}
	}
	return parts
}

func sourceRoutingInput(groups []nativeAnalysisGroup, source int, parts []RoutingPart, first bool, version uint8) (NativeEffects, []RoutingPart) {
	input := NativeEffects{}
	if first {
		input.Record, input.Visited = groups[source].record, groups[source].visited
		if version >= 3 {
			input.Terminal = groups[source].terminal
		}
	}
	routing := NativeRouting{Source: groups[source].record.URI, Version: version}
	work, edges := 0, 0
	for len(parts) > 0 && len(routing.Parts) < 8 {
		part := parts[0]
		availableWork, availableEdges := min(128-work, len(part.Work)), min(128-edges, len(part.Edges))
		if availableWork+availableEdges == 0 {
			break
		}
		routing.Parts = append(routing.Parts, RoutingPart{Target: part.Target, Work: part.Work[:availableWork], Edges: part.Edges[:availableEdges]})
		work, edges = work+availableWork, edges+availableEdges
		part.Work, part.Edges = part.Work[availableWork:], part.Edges[availableEdges:]
		if len(part.Work)+len(part.Edges) == 0 {
			parts = parts[1:]
		} else {
			parts[0] = part
		}
	}
	if len(routing.Parts) > 0 {
		input.Routing = &routing
	}
	return input, parts
}

func sourceRoutingIdentity(delivery [32]byte, chunk int, input NativeEffects) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("source-analysis-%x-%d-%x", delivery, chunk, digest), nil
}
