package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/repetition"
	"github.com/iakinsey/delver/report"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

type compactAnalysisCommit struct {
	GatewayBlocked bool
	ExcludedSites  []string
	ReportSequence uint64
	RoutingChanged bool
}

func (s *SpineStore) hasCompactEvidence(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	view, err := s.acquireSpineView(true)
	if err != nil {
		return false, err
	}
	defer view.reader.release()
	iter, err := view.reader.snapshot.NewIter(&pebble.IterOptions{LowerBound: spineEvidencePrefix, UpperBound: []byte{'Z', 1}})
	if err != nil {
		return false, err
	}
	defer iter.Close()
	found := iter.First()
	return found, iter.Error()
}

// This single-owner integration primitive cannot interpret a shard-local view
// as global family evidence. Multi-owner lookup/routing, migration, purge and
// reverse projection must be connected before runtime activation. It is not a
// singleton metadata coordinator for the sharded production implementation.
func (s *SpineStore) commitCompactAnalysisSingleOwner(ctx context.Context, analyzer frontier.EvidenceAnalyzer, id string, analysis message.CompositeAnalysis, links features.URIs, recordRepeated bool) (compactAnalysisCommit, error) {
	if len(s.buckets) != 4096 {
		return compactAnalysisCommit{}, errors.New("multi-owner compact evidence routing is not integrated")
	}
	input, err := codec.PrepareCompactAnalysisInput(ctx, analyzer, s.policy, id, analysis, links, recordRepeated)
	if err != nil {
		return compactAnalysisCommit{}, err
	}
	var out compactAnalysisCommit
	var prepared codec.CompactAnalysis
	request := spineRequest{commitGuard: func(commit func() error) error {
		return s.policy.GuardMany(prepared.References, func() error {
			if err := prepared.Revalidate(); err != nil {
				return err
			}
			return commit()
		})
	}}
	request.apply = func(view *spineView, batch *pebble.Batch) error {
		if err := s.validateCompactEvidenceVersion(ctx, view); err != nil {
			return err
		}
		if raw, err := s.preparedURLValue(view, []byte("format")); err != nil {
			return err
		} else if version, valid := spineFormatVersion(raw); valid && version >= 15 {
			return errNativeEventOwnership
		}
		var projection []repetition.Update
		routingChanged := false
		var err error
		prepared, err = input.Prepare(ctx, spineEvidenceReader{store: s, view: view}, codec.EvidenceCallbacks{
			AllocateSourceID: func(string, string) (int64, error) {
				if view.Next == 0 || view.Next >= 1<<50 {
					return 0, errors.New("native evidence source range exhausted")
				}
				id := int64(nativeIDBase + view.Next)
				view.Next++
				return id, nil
			},
			MarkRouting: func() error { routingChanged = true; return nil },
			Project:     func(u repetition.Update) error { projection = append(projection, u); return nil },
		})
		if err != nil {
			return err
		}
		if err := s.checkCompactFamilyCleanup(view, prepared.Mutations); err != nil {
			return err
		}
		out = compactAnalysisCommit{GatewayBlocked: prepared.GatewayBlocked, ExcludedSites: append([]string(nil), prepared.ExcludedSites...), RoutingChanged: routingChanged}
		if !prepared.Changed && len(prepared.Mutations) == 0 {
			return errSpineAlreadyCommitted
		}
		if len(prepared.Mutations) > 512 || len(projection) > 128 {
			return errors.New("native evidence exceeds bounded mutation count")
		}
		size := 0
		for _, row := range prepared.Mutations {
			size += len(row.Key) + len(row.Value)
			if size > maximumPageEventBytes-(32<<10) {
				return errors.New("native evidence exceeds byte budget")
			}
			raw := row.Value
			if row.Delete {
				raw = nil
			}
			if err := preparedURLSet(view, batch, spineEvidenceKey(row.Key), raw); err != nil {
				return err
			}
		}
		if routingChanged {
			key := spineEvidenceKey([]byte("native/evidence-routing"))
			previous, err := s.preparedURLValue(view, key)
			if err != nil {
				return err
			}
			var revision uint64
			if len(previous) > 0 {
				if err := json.Unmarshal(previous, &revision); err != nil {
					return err
				}
			}
			if revision == ^uint64(0) {
				return errors.New("native evidence routing revision exhausted")
			}
			raw, err := json.Marshal(revision + 1)
			if err != nil {
				return err
			}
			if err := preparedURLSet(view, batch, key, raw); err != nil {
				return err
			}
		}

		if len(projection) > 0 {
			if view.Next == 0 || view.Next >= 1<<56 {
				return errors.New("native evidence report sequence exhausted")
			}
			identity := sha256.Sum256([]byte(prepared.Receipt))
			event := ReportEffect{Sequence: view.Next, Identity: fmt.Sprintf("detector-%x", identity), Repeated: projection}
			if report.SourceReportRows(report.SourceReport{Repeated: projection}) > 512 {
				return errors.New("native evidence report exceeds row budget")
			}
			raw, err := json.Marshal(event)
			if err != nil {
				return err
			}
			if size+len(raw) > maximumPageEventBytes-(32<<10) {
				return errors.New("native evidence and report exceed byte budget")
			}
			if err := batch.Set(spineKey('e', view.Next), raw, nil); err != nil {
				return err
			}
			out.ReportSequence = view.Next
			view.Next++
		}
		return s.requireFormat(batch, 14)
	}
	err = s.submit(ctx, request).err
	if err != nil {
		return compactAnalysisCommit{}, err
	}
	return out, nil
}
