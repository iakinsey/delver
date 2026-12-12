package originfrontier

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/iakinsey/delver/frontier"
	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

func (q *PagedQueue) observeGatewayAnalysis(ctx context.Context, id string, analysis message.CompositeAnalysis, settings trap.Settings) (bool, error) {
	var links features.URIs
	if analysis.Has(features.UrlField) {
		if e := analysis.Load(features.UrlField, &links); e != nil {
			return false, e
		}
	}
	observation, e := frontier.PrepareGatewayObservation(ctx, analysis, links, &settings, q.options.Policy)
	if e != nil || observation == nil {
		return false, e
	}
	sources, e := q.NativeReportSources()
	if e != nil {
		return false, e
	}
	canonicalOwner := sources[q.options.Layout.Owner(observation.Site)].Store
	view, e := canonicalOwner.acquireSpineView(true)
	if e != nil {
		return false, e
	}
	raw, e := canonicalOwner.preparedURLValue(view, spineEvidenceKey([]byte("trap/allow/"+observation.Site)))
	view.reader.release()
	if e != nil {
		return false, e
	}
	event := codec.GatewayOwnerEvent{Identity: id, Observation: *observation, Settings: settings, At: time.Now().UnixNano(), Allowed: len(raw) > 0}
	node := int(q.options.Layout.Owners[TrapFamilyBucket(codec.GatewayOwnerID(observation.ID))])
	decision, e := sources[node].Store.applyGatewayOwnerEvent(ctx, event)
	if e != nil || decision == nil {
		return false, e
	}
	// Exemption changes are rechecked by the site owner even when the family
	// receipt predates that change. The outbox also survives interruption here.
	return q.ApplyTrapSiteDecision(ctx, *decision)
}

func (s *SpineStore) applyGatewayOwnerEvent(ctx context.Context, event codec.GatewayOwnerEvent) (*frontier.TrapDecision, error) {
	if !s.buckets[TrapFamilyBucket(codec.GatewayOwnerID(event.Observation.ID))] {
		return nil, ErrFenced
	}
	raw, e := json.Marshal(event)
	if e != nil {
		return nil, e
	}
	if len(raw) > maximumPageEventBytes-(32<<10) {
		return nil, errors.New("bounded gateway event required")
	}
	var input codec.GatewayOwnerEvent
	if e = json.Unmarshal(raw, &input); e != nil {
		return nil, e
	}
	fence := s.policy.WriteFence()
	var transition codec.GatewayOwnerTransition
	e = s.submit(ctx, spineRequest{nativeKey: fmt.Sprintf("gateway-owner/%x", sha256.Sum256(raw)), nativeRows: 128, nativeWork: 1, commitGuard: func(write func() error) error {
		return s.policy.GuardMany(transition.References, func() error {
			if e := fence(); e != nil {
				return e
			}
			return write()
		})
	}, apply: func(view *spineView, batch *pebble.Batch) error {
		var err error
		transition, err = codec.PrepareGatewayOwnerEvent(ctx, spineEvidenceReader{store: s, view: view}, input)
		if err != nil {
			return err
		}
		if transition.Replay {
			return errSpineAlreadyCommitted
		}
		size := 0
		for _, row := range transition.Mutations {
			size += len(row.Key) + len(row.Value)
			if size > maximumPageEventBytes-(32<<10) {
				return errors.New("gateway mutation exceeds byte budget")
			}
			value := row.Value
			if row.Delete {
				value = nil
			}
			if err = preparedURLSet(view, batch, spineEvidenceKey(row.Key), value); err != nil {
				return err
			}
		}
		return s.requirePreparedFormat(view, batch, 29)
	}}).err
	return transition.Decision, e
}
