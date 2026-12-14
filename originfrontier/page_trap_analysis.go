package originfrontier

import (
	"context"
	"errors"
	"time"

	codec "github.com/iakinsey/delver/frontiercodec"
	"github.com/iakinsey/delver/protection"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

// ObserveTrapAnalysis receives only existing derived observations. The current
// site's exclusion is durable before the caller publishes child work; other
// selected sites remain in the family owner's restart-safe decision outbox.
func (q *PagedQueue) ObserveTrapAnalysis(ctx context.Context, id string, analysis message.CompositeAnalysis, settings trap.Settings) (bool, error) {
	if err := settings.Validate(); err != nil {
		return false, err
	}
	if !settings.Enabled {
		return false, nil
	}
	if err := q.observePatternAnalysis(ctx, id, analysis, settings); err != nil {
		return false, err
	}
	uri := analysis.EffectiveURI
	if uri == "" {
		uri = analysis.URI
	}
	if err := q.options.Policy.Check(uri); err != nil {
		return false, err
	}
	blocked, err := q.TrapSiteBlocked(ctx, uri)
	if err != nil || blocked {
		return blocked, err
	}
	var adversarial features.Adversarial
	if !analysis.LoadPermissive(features.AdversarialField, &adversarial) || adversarial.Structure == nil || len(adversarial.Structure.Signature) != 64 || adversarial.Structure.Tokens < 5 {
		return false, nil
	}
	at := time.Now()
	defer func() {
		if c := q.controller.Load(); c != nil {
			c.Measure("frontier_trap_analysis", time.Since(at))
		}
	}()
	observation := *adversarial.Structure
	// Never attribute a final response's structure to an unobserved redirector.
	if observation.URI != uri || observation.Site != site.Key(uri) {
		return false, errors.New("trap observation differs from response location")
	}
	observation.Destinations = nil
	for _, destination := range adversarial.Structure.Destinations {
		if err := q.options.Policy.Check(site.HTTPURL(destination)); errors.Is(err, protection.ErrBlocked) {
			continue
		} else if err != nil {
			return false, err
		}
		observation.Destinations = append(observation.Destinations, destination)
	}
	match, err := q.MatchTrapOwner(ctx, observation, settings)
	if err != nil {
		return false, err
	}
	if match.Limited {
		return false, nil
	}
	family := match.FamilyID
	if family == "" {
		if observation.Links < settings.MinimumLinks {
			return false, nil
		}
		family = trap.FamilyID(observation.Signature)
	}
	result, err := q.ApplyTrapOwnerEvent(ctx, codec.TrapOwnerEvent{Identity: id, FamilyID: family, At: time.Now().UnixNano(), Observation: observation, Settings: settings})
	if err != nil {
		return false, err
	}
	if result.Current == nil {
		return false, nil
	}
	return q.ApplyTrapSiteDecision(ctx, *result.Current)
}
