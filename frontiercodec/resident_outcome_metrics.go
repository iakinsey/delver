package frontiercodec

// Outcome projections never own scheduling. The URL owner has already committed
// its lifecycle event; this replayable operation durably records hash ownership
// and site rewards before the existing worker may acknowledge its delivery.
import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/types/features"
	"github.com/iakinsey/delver/types/message"
)

type residentReward struct {
	Revision uint64
	Value    float64
	LastHash string
}
type residentOutcomeCounts struct{ Outcomes, UniqueHTML int64 }
type residentMetricReceipt struct{ Digest string }

func responseIsHTML(r message.FetcherResponse) bool {
	if !r.Success || r.HTTPCode < 200 || r.HTTPCode >= 300 || r.ContentMD5 == "" {
		return false
	}
	for k, values := range r.Header {
		if strings.EqualFold(k, "Content-Type") {
			for _, v := range values {
				if strings.Contains(strings.ToLower(v), "text/html") {
					return true
				}
			}
		}
	}
	return false
}
func (s *ResidentFrontier) projectResidentOutcome(ctx context.Context, r message.FetcherResponse, receipt residentOutcomeReceipt) error {
	if !receipt.Terminal {
		return nil
	}
	owner, _, err := s.owner(r.URI)
	if err != nil {
		return err
	}
	input, err := json.Marshal(struct {
		Response message.FetcherResponse
		Host     string
	}{r, receipt.Host})
	if err != nil {
		return err
	}
	digest := fmtDigest(sha256.Sum256(input))
	key := "native/outcome-metrics/" + site.Key(r.URI) + "/" + receipt.Delivery
	// Only duplicate attempts for this exact delivery share preparation. Other
	// URLs and physical shards remain independent. A prepared numeric effect is
	// not a semantic replay identity after another attempt has committed it.
	unlock, err := s.lab.lockOperationContext(ctx, "resident-metrics/"+receipt.Delivery)
	if err != nil {
		return err
	}
	defer unlock()
	// Retry only optimistic metadata conflicts. There is no new scheduler,
	// process-wide writer, background ack or unsynced telemetry path.
	for attempt := 0; attempt < 16; attempt++ {
		if err := s.healthError(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		prep := s.lab.prepareEvidence(owner)
		prep.exactReads = true
		tx := newEvidenceTransaction(ctx, prep, "resident-metrics/"+receipt.Delivery)
		var previous residentMetricReceipt
		err = tx.Read(key, &previous)
		if err == nil {
			prep.Close()
			if previous.Digest != digest {
				return errors.New("outcome metrics replay changed payload")
			}
			return s.refreshResidentReward(ctx, owner, site.Key(r.URI))
		}
		if err != frontier.ErrEvidenceMissing {
			prep.Close()
			return err
		}
		var reward residentReward
		scoreKey := "site_reward/" + site.Key(r.URI)
		if err = tx.Read(scoreKey, &reward); err != nil && err != frontier.ErrEvidenceMissing {
			prep.Close()
			return err
		}
		unique := false
		if responseIsHTML(r) {
			hashKey := "hash/" + r.ContentMD5
			err = tx.Exists([]byte(hashKey))
			if err == frontier.ErrEvidenceMissing {
				unique = true
				err = tx.Write(hashKey, true)
			}
			if err != nil {
				prep.Close()
				return err
			}
			reward.LastHash = r.ContentMD5
		}
		if reward.Revision == ^uint64(0) {
			prep.Close()
			return errors.New("reward revision exhausted")
		}
		reward.Revision++
		reward.Value = .8*reward.Value + .2*(frontier.HTMLReward{}).Reward(r, unique)
		var counts residentOutcomeCounts
		if err = tx.Read("native/outcome-counts", &counts); err != nil && err != frontier.ErrEvidenceMissing {
			prep.Close()
			return err
		}
		if counts.Outcomes == int64(^uint64(0)>>1) || unique && counts.UniqueHTML == int64(^uint64(0)>>1) {
			prep.Close()
			return errors.New("outcome counter overflow")
		}
		counts.Outcomes++
		if unique {
			counts.UniqueHTML++
		}
		if err = tx.Write(scoreKey, reward); err == nil {
			err = tx.Write("native/outcome-counts", counts)
		}
		if err == nil {
			err = tx.Write(key, residentMetricReceipt{Digest: digest})
		}
		if err == nil {
			err = tx.buffer.Flush(ctx)
		}
		if err != nil {
			prep.Close()
			return err
		}
		op, e := prep.plan("resident-metrics/"+receipt.Delivery, []string{r.URI, r.EffectiveURI})
		if e != nil {
			prep.Close()
			return e
		}
		err = s.lab.commitCheckedOperation(ctx, op, s.policy)
		prep.Close()
		if errors.Is(err, ErrReadChanged) {
			continue
		}
		if err == nil {
			return s.refreshResidentReward(ctx, owner, site.Key(r.URI))
		}
		return err
	}
	return fmt.Errorf("outcome projection contention: %w", ErrReadChanged)
}

func (s *ResidentFrontier) Outcome(r message.FetcherResponse) error {
	receipt, err := s.applyResidentOutcome(context.Background(), r)
	if err != nil {
		return fmt.Errorf("resident fetch outcome: %w", err)
	}
	if err := s.projectResidentOutcome(context.Background(), r, receipt); err != nil {
		return fmt.Errorf("resident outcome projection: %w", err)
	}
	return nil
}
func (s *ResidentFrontier) AccumulateAnalysis(ctx context.Context, id string, c message.CompositeAnalysis, links features.URIs) (bool, error) {
	receipt, err := s.applyResidentOutcome(ctx, c.FetcherResponse)
	if err != nil {
		return false, fmt.Errorf("resident analysis outcome: %w", err)
	}
	if err = s.projectResidentOutcome(ctx, c.FetcherResponse, receipt); err != nil {
		return false, fmt.Errorf("resident analysis projection: %w", err)
	}
	if s.detector == nil {
		return false, nil
	}
	changed, err := s.detector.AccumulateEvidence(ctx, id+"\x00"+outcomeDelivery(c.FetcherResponse), c, links, receipt.RecordRepeated)
	if err != nil {
		return changed, fmt.Errorf("resident detector accumulation: %w", err)
	}
	return changed, nil
}
func (s *ResidentFrontier) readRewardProjection(candidates []frontier.Candidate) (map[string]float64, error) {
	if len(candidates) > 128 {
		return nil, errorsLimit
	}
	scores := map[string]float64{}
	ctx := context.Background()
	// Administrative/differential inspection only. This deliberately does NOT
	// implement FrontierStore.Scores: adaptive selection must read shard-owned
	// resident rewards, not issue database reads during scheduling.
	for _, c := range candidates {
		if _, ok := scores[c.Request.Host]; ok {
			continue
		}
		owner, _, err := s.owner(c.Request.URI)
		if err != nil {
			return nil, err
		}
		var reward residentReward
		raw, err := s.engines[owner.Shard].Get(ctx, []byte("site_reward/"+site.Key(c.Request.URI)))
		if err == nil {
			if err = json.Unmarshal(raw, &reward); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		scores[c.Request.Host] = reward.Value
	}
	return scores, nil
}
