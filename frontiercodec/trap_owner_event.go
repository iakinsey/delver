package frontiercodec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"time"

	"github.com/iakinsey/delver/frontier"
	"github.com/iakinsey/delver/site"
	"github.com/iakinsey/delver/trap"
)

var ErrTrapEventMigration = errors.New("trap family requires explicit event-owner conversion")

type TrapOwnerEvent struct {
	Identity, FamilyID string
	At                 int64
	Observation        trap.Observation
	Settings           trap.Settings
}
type TrapOwnerResult struct {
	Replay                          bool
	FreshLinks, Redundancy, Novelty float64
	Current                         *frontier.TrapDecision
}
type TrapOwnerTransition struct {
	Result     TrapOwnerResult
	Family     trap.Family
	Digest     string
	Mutations  []Mutation
	References []string
}
type TrapOwnerDecision struct {
	Completed bool                  `json:"completed,omitempty"`
	URI       string                `json:"uri"`
	Decision  frontier.TrapDecision `json:"decision"`
}
type TrapOwnerEffects struct {
	Decisions []TrapOwnerDecision
	Locations []string
}
type trapOwnerMode struct {
	Version   int
	Signature []uint64
}
type trapOwnerReceipt struct {
	URI, Digest string
	Result      TrapOwnerResult
}
type trapOwnerState struct {
	Epoch     string
	Locations []string
}

func TrapOwnerEpoch(settings trap.Settings) string {
	raw, _ := json.Marshal(struct {
		Version  int
		Settings trap.Settings
	}{1, settings})
	return familyHash(raw)
}

// PrepareTrapOwnerEvent advances one selected family. The caller owns lookup,
// canonical-site decisions and the physical commit; this helper owns no Lab,
// scheduler, mutex, goroutine or storage connection.
func PrepareTrapOwnerEvent(ctx context.Context, reader Reader, input TrapOwnerEvent, cached *trap.Family, cachedDigest string) (TrapOwnerTransition, error) {
	var out TrapOwnerTransition
	if reader == nil || input.Identity == "" || len(input.Identity) > 512 || input.At <= 0 {
		return out, errors.New("bounded trap event and owner reader required")
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := input.Settings.Validate(); err != nil {
		return out, err
	}
	if !input.Settings.Enabled {
		return out, nil
	}
	for _, v := range []float64{input.Settings.Similarity, input.Settings.Redundancy, input.Settings.Novelty, input.Settings.FreshLinks, input.Settings.CrossSiteLinks, input.Observation.CrossSiteLinks} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return out, errors.New("finite trap measurements required")
		}
	}
	o := input.Observation
	if o.Site == "" || site.Key(o.URI) != o.Site {
		return out, errors.New("trap observation has invalid site ownership")
	}
	uri, err := url.Parse(o.URI)
	if err != nil || uri.User != nil || uri.Hostname() == "" || (uri.Scheme != "http" && uri.Scheme != "https") {
		return out, errors.New("credential-free trap location required")
	}
	if len(o.Signature) != 64 || o.Tokens < 5 || o.Tokens > 100000 || len(o.Patterns) > 128 || len(o.Targets) > 128 || len(o.Destinations) > 128 || o.Links < 0 || o.Links > 10000 || o.CrossSiteLinks < 0 || o.CrossSiteLinks > 1 {
		return out, errors.New("trap observation exceeds supported extraction bounds")
	}
	for _, destination := range o.Destinations {
		if destination == "" || site.Key(site.HTTPURL(destination)) != destination {
			return out, errors.New("invalid canonical trap destination")
		}
	}
	if id, err := hex.DecodeString(input.FamilyID); err != nil || len(id) != 12 {
		return out, errors.New("trap family digest required")
	}
	epoch := TrapOwnerEpoch(input.Settings)
	payload, err := json.Marshal(struct {
		Identity, Family, Epoch string
		Observation             trap.Observation
	}{input.Identity, input.FamilyID, epoch, o})
	if err != nil {
		return out, err
	}
	digest := familyHash(payload)
	ref := familyHash([]byte(epoch + "\x00" + o.Site + "\x00" + input.Identity))
	receiptKey := []byte("native/trap-owner-receipt/" + o.Site + "/" + input.FamilyID + "/" + ref)
	if raw, err := reader.Get(ctx, receiptKey); err == nil {
		var receipt trapOwnerReceipt
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return out, err
		}
		if receipt.URI != o.URI || receipt.Digest != digest {
			return out, errors.New("trap event replay changed payload")
		}
		out.Result = receipt.Result
		out.Result.Replay = true
		return out, nil
	} else if !errors.Is(err, ErrNotFound) {
		return out, err
	}
	key := "trap/family/" + input.FamilyID
	storage := FamilyParts{evidenceCodecReader{reader}}
	previous, err := storage.header(ctx, familyPrefix(key))
	fresh := errors.Is(err, ErrNotFound)
	if err != nil && !fresh {
		return out, err
	}
	var family trap.Family
	if fresh {
		if input.FamilyID != trap.FamilyID(o.Signature) {
			return out, errors.New("new trap family must use exact signature identity")
		}
		if o.Links < input.Settings.MinimumLinks {
			return out, nil
		}
		family = trap.Family{ID: input.FamilyID, Signature: append([]uint64(nil), o.Signature...)}
	} else {
		modeRaw, err := reader.Get(ctx, []byte("native/trap-owner-mode/"+input.FamilyID))
		if errors.Is(err, ErrNotFound) {
			return out, ErrTrapEventMigration
		}
		if err != nil {
			return out, err
		}
		var mode trapOwnerMode
		if err := json.Unmarshal(modeRaw, &mode); err != nil {
			return out, err
		}
		if mode.Version != 1 || previous.TrapLog == nil || !equalU64(mode.Signature, previous.TrapLog.Signature) {
			return out, ErrTrapEventMigration
		}
		if cached != nil && cachedDigest == previous.Digest {
			family = *cached
		} else {
			family, _, err = storage.LoadTrap(ctx, key)
			if err != nil {
				return out, err
			}
		}
		if family.ID != input.FamilyID || !equalU64(family.Signature, mode.Signature) {
			return out, errors.New("trap owner family identity changed")
		}
	}
	similarity := trap.Similarity(family.Signature, o.Signature)
	if similarity < input.Settings.Similarity {
		return out, errors.New("trap observation does not qualify for selected family")
	}
	prepared, next, err := prepareTrapLogAdvance(key, previous, family, o, input.Settings)
	if err != nil {
		return out, err
	}
	out.Family = next
	out.Digest = prepared.Digest
	out.Result = TrapOwnerResult{FreshLinks: prepared.FreshLinks, Redundancy: prepared.Redundancy, Novelty: prepared.Novelty}
	stateKey := []byte("native/trap-owner-state/" + input.FamilyID)
	var state trapOwnerState
	if raw, err := reader.Get(ctx, stateKey); err == nil {
		if err := json.Unmarshal(raw, &state); err != nil {
			return TrapOwnerTransition{}, err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return TrapOwnerTransition{}, err
	}
	if len(state.Locations) > 1000 {
		return TrapOwnerTransition{}, errors.New("trap notification window exceeds bound")
	}
	seen := map[string]bool{}
	if !fresh && state.Epoch == epoch {
		for _, location := range state.Locations {
			seen[location] = true
		}
	}
	active := map[string]bool{}
	for _, observation := range next.Observations {
		active[observation.Site] = true
	}
	var decisions []frontier.TrapDecision
	if len(prepared.Eligible) >= 3 && input.Settings.Automatic {
		sites := make([]string, 0, len(prepared.Eligible))
		for canonical := range prepared.Eligible {
			sites = append(sites, canonical)
		}
		sort.Strings(sites)
		for _, canonical := range sites {
			decision := frontier.TrapDecision{CrossSiteLinks: o.CrossSiteLinks, FreshLinks: prepared.FreshLinks, Site: canonical, Family: input.FamilyID, At: time.Unix(0, input.At).UTC(), Samples: prepared.Qualified[canonical], Sites: len(prepared.Eligible), Similarity: similarity, Redundancy: prepared.Redundancy, Novelty: prepared.Novelty, Reason: "repeated_structure_and_discovery_with_low_novelty", Settings: input.Settings}
			if canonical == o.Site {
				copy := decision
				out.Result.Current = &copy
			}
			location := site.HTTPURL(canonical)
			if !seen[location] {
				decisions = append(decisions, decision)
				seen[location] = true
			}
		}
	}
	state = trapOwnerState{Epoch: epoch}
	for canonical := range active {
		location := site.HTTPURL(canonical)
		if seen[location] {
			state.Locations = append(state.Locations, location)
		}
	}
	sort.Strings(state.Locations)
	out.Mutations = append(out.Mutations, prepared.logWrites...)
	stateRaw, _ := json.Marshal(state)
	directory, _ := json.Marshal(key)
	receipt, _ := json.Marshal(trapOwnerReceipt{URI: o.URI, Digest: digest, Result: out.Result})
	out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: stateKey, Value: stateRaw}}, Mutation{Record: Record{Key: familyDirectoryKey(key), Value: directory}}, Mutation{Record: Record{Key: receiptKey, Value: receipt}})
	if fresh {
		mode, _ := json.Marshal(trapOwnerMode{Version: 1, Signature: next.Signature})
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: []byte("native/trap-owner-mode/" + input.FamilyID), Value: mode}})
		for _, prefix := range trap.BandPrefixes("trap/band/", next.Signature) {
			out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: append(prefix, []byte(input.FamilyID)...), Value: []byte("true")}})
		}
	}
	for offset := 0; offset < len(decisions); offset += 16 {
		effects := TrapOwnerEffects{}
		for _, decision := range decisions[offset:min(offset+16, len(decisions))] {
			location := site.HTTPURL(decision.Site)
			effects.Decisions = append(effects.Decisions, TrapOwnerDecision{URI: location, Decision: decision})
			effects.Locations = append(effects.Locations, location)
		}

		raw, _ := json.Marshal(effects)
		out.Mutations = append(out.Mutations, Mutation{Record: Record{Key: []byte(fmt.Sprintf("native/trap-owner-effects/%s/%s/%04d", input.FamilyID, ref, offset/16)), Value: raw}})
	}
	refs := newEvidenceReferences(nil)
	refs.add(o.URI)
	for _, destination := range o.Destinations {
		refs.add(site.HTTPURL(destination))
	}
	for _, observation := range next.Observations {
		refs.add(observation.URI)
	}
	for _, destination := range next.Destinations {
		refs.add(site.HTTPURL(destination))
	}
	for _, row := range out.Mutations {
		if err := refs.visit(row); err != nil {
			return TrapOwnerTransition{}, err
		}
	}
	out.References = refs.sorted()
	sort.Slice(out.Mutations, func(i, j int) bool { return bytes.Compare(out.Mutations[i].Key, out.Mutations[j].Key) < 0 })
	if len(out.Mutations) > 128 {
		return TrapOwnerTransition{}, errors.New("trap event exceeds transaction record budget")
	}
	return out, ctx.Err()
}

func ReadTrapOwnerCandidate(ctx context.Context, reader Reader, id string) ([]uint64, error) {
	raw, err := reader.Get(ctx, []byte("native/trap-owner-mode/"+id))
	if err != nil {
		return nil, err
	}
	var mode trapOwnerMode
	if err := json.Unmarshal(raw, &mode); err != nil {
		return nil, err
	}
	if mode.Version != 1 || len(mode.Signature) != 64 {
		return nil, errors.New("unsupported trap owner lookup mode")
	}
	return mode.Signature, nil
}

// Committed sequence is an observation count, not a hostname-dependent score.
// It avoids exact-prototype preference keeping simultaneous first proposals
// permanently separate. New families cannot displace established qualifying
// evidence merely by having a slightly closer structural signature.
type TrapOwnerCandidate struct {
	Signature    []uint64
	Observations uint64
}

func ReadTrapOwnerSummary(ctx context.Context, reader Reader, id string) (TrapOwnerCandidate, error) {
	signature, err := ReadTrapOwnerCandidate(ctx, reader, id)
	if err != nil {
		return TrapOwnerCandidate{}, err
	}
	header, err := (FamilyParts{evidenceCodecReader{reader}}).header(ctx, familyPrefix("trap/family/"+id))
	if err != nil {
		return TrapOwnerCandidate{}, err
	}
	if header.TrapLog == nil || header.TrapLog.Version != 1 || header.TrapLog.ID != id || !equalU64(header.TrapLog.Signature, signature) || header.TrapLog.Sequence == 0 {
		return TrapOwnerCandidate{}, errors.New("trap candidate differs from committed evidence")
	}
	return TrapOwnerCandidate{Signature: signature, Observations: header.TrapLog.Sequence}, ctx.Err()
}
