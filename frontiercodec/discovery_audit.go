package frontiercodec

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/protection"
)

// DiscoveryAudit counts logical work in a bounded, owner-exported cohort. The
// state-neutral count is deliberately a candidate for differential verification,
// not permission to discard a delivery or skip a protection write fence.
type DiscoveryAudit struct {
	Complete                      bool             `json:"complete"`
	Scope                         string           `json:"scope"`
	Policy                        string           `json:"policy"`
	Events                        int64            `json:"events"`
	BlockedEvents                 int64            `json:"blocked_events"`
	UniqueURLs                    int              `json:"unique_urls"`
	ExactRequestVariants          int              `json:"exact_request_variants"`
	ExactRepeatedEvents           int64            `json:"exact_repeated_events"`
	SourceRelationships           int              `json:"source_relationships"`
	ReceiptChunks                 int              `json:"receipt_chunks"`
	KnownIdentityEvents           int64            `json:"known_identity_events"`
	RetainedStateEvents           int64            `json:"retained_state_events"`
	ReferenceOnlyEvents           int64            `json:"reference_only_events"`
	UnretainedUniqueURLs          int              `json:"unretained_unique_urls"`
	BetterTraversalEvents         int64            `json:"better_traversal_events"`
	NoTraversalEffectEvents       int64            `json:"no_traversal_effect_events"`
	NormalPinnedNeutralCandidates int64            `json:"normal_pinned_neutral_candidates"`
	ProvenanceChecksRequired      int64            `json:"provenance_checks_required"`
	NonstandardDeliveries         int64            `json:"nonstandard_deliveries"`
	States                        map[string]int64 `json:"states"`
	Ranges                        map[string]int64 `json:"ranges"`
}

// AuditDiscoveryWork reads metadata only. Bound the cohort and retained payloads
// independently of full primary-history size; the primary stream is scanned once.
func AuditDiscoveryWork(ctx context.Context, staged, primary io.Reader, policy protection.RecoveryPolicy, exclusionPolicy string) (DiscoveryAudit, error) {
	out := DiscoveryAudit{Scope: "bounded captured discovery cohort; no fetches; candidate-neutral events require differential proof", Policy: policy.Digest, States: map[string]int64{}, Ranges: map[string]int64{}}
	if err := policy.Validate(); err != nil {
		return out, err
	}
	match := protection.NewMatcher(policy.Entries, policy.Targets)
	type entry struct {
		events []frontier.ReplayStagedRecord
		state  *frontier.ReplayPrimaryRecord
	}
	urls := map[string]*entry{}
	requests := map[string]bool{}
	sources := map[string]bool{}
	receipts := map[string]bool{}
	retained := 0
	inspected := 0
	scan := func(r io.Reader, visit func([]byte) error) error {
		s := bufio.NewScanner(r)
		s.Buffer(make([]byte, 64<<10), 8<<20)
		for s.Scan() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(s.Bytes()); err != nil {
				return err
			}
		}
		return s.Err()
	}
	err := scan(staged, func(raw []byte) error {
		if inspected >= 131072 {
			return errors.New("discovery audit cohort exceeds 131072 records")
		}
		inspected++
		var row frontier.ReplayStagedRecord
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		uri, err := frontiermodel.Normalize(row.Request.URI, "")
		if err != nil || uri != row.Canonical || row.Receipt == "" || !strings.HasPrefix(row.Key, "staged/") {
			return errors.New("invalid owner-exported discovery")
		}
		if match.Matches(uri) {
			out.BlockedEvents++
			return nil
		}
		row.Request.URI = uri
		out.Events++
		receipts[row.Receipt] = true
		if len(row.Key) > len("staged/") {
			out.Ranges[row.Key[len("staged/"):len("staged/")+1]]++
		}
		if row.ID > 0 {
			out.KnownIdentityEvents++
		}
		e := urls[uri]
		if e == nil {
			e = &entry{}
			urls[uri] = e
		}
		e.events = append(e.events, row)
		wire, err := json.Marshal(row.Request)
		if err != nil {
			return err
		}
		key := string(wire)
		if !requests[key] {
			retained += len(key)
			requests[key] = true
		}
		pair := uri + "\x00" + row.Request.Origin
		if !sources[pair] {
			retained += len(pair)
			sources[pair] = true
		}
		retained += len(raw)
		if retained > 256<<20 {
			return errors.New("discovery audit retained-input budget exceeds 256 MiB")
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	err = scan(primary, func(raw []byte) error {
		var row frontier.ReplayPrimaryRecord
		if err := json.Unmarshal(raw, &row); err != nil {
			return err
		}
		e := urls[row.Candidate.Request.URI]
		if e == nil {
			return nil
		}
		if e.state != nil {
			return errors.New("duplicate primary URL in owner export")
		}
		for _, event := range e.events {
			if event.ID > 0 && event.ID != row.ID {
				return errors.New("captured URL identity mismatch")
			}
		}
		retained += len(raw)
		if retained > 256<<20 {
			return errors.New("discovery audit retained-state budget exceeds 256 MiB")
		}
		e.state = &row
		return nil
	})
	if err != nil {
		return out, err
	}
	for _, e := range urls {
		if e.state == nil {
			out.UnretainedUniqueURLs++
		}
		for _, event := range e.events {
			r := event.Request
			if r.Attempt != 0 || r.RequestID != "" || r.FrontierGeneration != "" || r.QueuedAt != 0 || r.Host != "" || r.Protocol != "" {
				out.NonstandardDeliveries++
			}
			if e.state == nil {
				if event.ID > 0 {
					out.ReferenceOnlyEvents++
				}
				continue
			}
			current := e.state.Candidate
			out.RetainedStateEvents++
			out.States[current.State]++
			if r.BetterTraversalThan(current.Request) {
				out.BetterTraversalEvents++
			}
			if current.State == "excluded" || !frontiermodel.CoalescibleDiscovery(current, r, exclusionPolicy) {
				continue
			}
			out.NoTraversalEffectEvents++
			cleanSources := !match.Matches(current.Request.Origin) && !match.Matches(current.Request.ScopeRoot)
			if current.NormalPinned && !current.Repeated && !e.state.TrapExcluded && cleanSources && r.Attempt == 0 && r.RequestID == "" && r.FrontierGeneration == "" && r.QueuedAt == 0 && r.Host == "" && r.Protocol == "" {
				out.NormalPinnedNeutralCandidates++
			} else {
				out.ProvenanceChecksRequired++
			}
		}
	}
	out.UniqueURLs = len(urls)
	out.ExactRequestVariants = len(requests)
	out.ExactRepeatedEvents = out.Events - int64(len(requests))
	out.SourceRelationships = len(sources)
	out.ReceiptChunks = len(receipts)
	out.Complete = true
	return out, nil
}
